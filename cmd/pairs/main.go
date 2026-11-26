// pairs — пары статей для ручной разметки «одно событие или нет» и подбор
// порога объединения по разметке (день 2).
//
//	pairs sample    — 50 пар в labels/pairs.csv: для каждой статьи ближайшая
//	                  статья другого источника в пределах 72 ч, затем поровну
//	                  из каждого диапазона сходства. Сходство в файл не пишем,
//	                  чтобы не подсказывать при разметке.
//	pairs calibrate — по размеченному файлу для каждой модели и порога:
//	                  точность и полнота объединения, рекомендуемый порог.
//	pairs import    — разметку из файла в таблицу labels.
package main

import (
	"encoding/csv"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"liusterka/poc/internal/poc"
)

var header = []string{"pair", "source_a", "title_a", "lead_a", "source_b", "title_b", "lead_b", "label", "comment"}

func main() {
	poc.LoadEnv(".env")
	if len(os.Args) < 2 {
		log.Fatal("usage: pairs sample|calibrate|import [flags]")
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	dbPath := fs.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	file := fs.String("file", "labels/pairs.csv", "файл пар")
	model := fs.String("model", poc.Env("EMBED_MODEL", "qwen3-embedding:0.6b"), "sample: модель для поиска пар")
	models := fs.String("models", poc.Env("EMBED_MODEL", "qwen3-embedding:0.6b")+","+poc.Env("EMBED_MODEL_ALT", "qwen3-embedding:4b"), "calibrate: модели через запятую")
	n := fs.Int("n", 50, "sample: число пар")
	minSim := fs.Float64("min", 0.45, "sample: нижняя граница сходства")
	precision := fs.Float64("precision", 0.9, "calibrate: минимальная точность (доля верных объединений)")
	seed := fs.Uint64("seed", 2, "sample: зерно случайного выбора")
	fs.Parse(args)

	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	switch cmd {
	case "sample":
		vecs, err := poc.LoadVecs(db, *model)
		if err != nil {
			log.Fatal(err)
		}
		arts, err := poc.LoadArticles(db, 300)
		if err != nil {
			log.Fatal(err)
		}
		sample(arts, vecs, *n, float32(*minSim), *seed, *file)
	case "calibrate":
		rows := readPairs(*file)
		for _, m := range strings.Split(*models, ",") {
			vecs, err := poc.LoadVecs(db, m)
			if err != nil {
				log.Fatal(err)
			}
			calibrate(m, rows, vecs, *precision)
		}
	case "import":
		rows := readPairs(*file)
		now := time.Now().UTC().Format(poc.TimeFmt)
		for _, r := range rows {
			if _, err := db.Exec(`INSERT INTO labels (kind, ref_id, label, comment, labeled_at) VALUES ('pair', ?, ?, ?, ?)
				ON CONFLICT (kind, ref_id) DO UPDATE SET label = excluded.label, comment = excluded.comment, labeled_at = excluded.labeled_at`,
				r.ref, r.label, r.comment, now); err != nil {
				log.Fatal(err)
			}
		}
		fmt.Println("записано меток:", len(rows))
	default:
		log.Fatalf("неизвестная команда %q", cmd)
	}
}

type pair struct {
	a, b poc.Article
	sim  float32
}

func sample(arts []poc.Article, vecs map[int64][]float32, n int, minSim float32, seed uint64, file string) {
	var with []poc.Article
	for _, a := range arts {
		if vecs[a.ID] != nil {
			with = append(with, a)
		}
	}
	// Ближайший сосед каждой статьи: другой источник, не точный дубль, разница во времени до 72 ч.
	nearest := make([]pair, len(with))
	var wg sync.WaitGroup
	idx := make(chan int)
	for w := 0; w < runtime.NumCPU(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				a := with[i]
				best := pair{a: a, sim: -1}
				for _, b := range with {
					if b.SourceID == a.SourceID || (a.Hash != "" && a.Hash == b.Hash) {
						continue
					}
					if d := a.Time.Sub(b.Time); d > 72*time.Hour || d < -72*time.Hour {
						continue
					}
					if s := poc.Dot(vecs[a.ID], vecs[b.ID]); s > best.sim {
						best.b, best.sim = b, s
					}
				}
				nearest[i] = best
			}
		}()
	}
	for i := range with {
		idx <- i
	}
	close(idx)
	wg.Wait()

	// Пара A–B и B–A — одна пара. Делим по диапазонам сходства шагом 0,05.
	seen := map[string]bool{}
	bins := map[int][]pair{}
	for _, p := range nearest {
		if p.sim < minSim {
			continue
		}
		lo, hi := p.a.ID, p.b.ID
		if lo > hi {
			lo, hi = hi, lo
		}
		key := fmt.Sprintf("%d-%d", lo, hi)
		if seen[key] {
			continue
		}
		seen[key] = true
		bins[int(p.sim*20)] = append(bins[int(p.sim*20)], p)
	}
	var keys []int
	for k := range bins {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	rng := rand.New(rand.NewPCG(seed, seed))
	fmt.Println("пар-кандидатов по диапазонам сходства:")
	for _, k := range keys {
		fmt.Printf("  %.2f–%.2f: %d\n", float64(k)/20, float64(k+1)/20, len(bins[k]))
		rng.Shuffle(len(bins[k]), func(i, j int) { bins[k][i], bins[k][j] = bins[k][j], bins[k][i] })
	}
	// По кругу берем по одной паре из каждого диапазона, пока не наберем n.
	var picked []pair
	for len(picked) < n {
		took := false
		for _, k := range keys {
			if len(picked) < n && len(bins[k]) > 0 {
				picked = append(picked, bins[k][0])
				bins[k] = bins[k][1:]
				took = true
			}
		}
		if !took {
			break
		}
	}
	rng.Shuffle(len(picked), func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })

	f, err := os.Create(file)
	if err != nil {
		log.Fatal(err)
	}
	w := csv.NewWriter(f)
	w.Write(header)
	for _, p := range picked {
		w.Write([]string{fmt.Sprintf("%d-%d", p.a.ID, p.b.ID), p.a.Source, p.a.Title, p.a.Lead,
			p.b.Source, p.b.Title, p.b.Lead, "", ""})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		log.Fatal(err)
	}
	f.Close()
	fmt.Printf("%d пар в %s; в колонке label — yes (одно событие) или no\n", len(picked), file)
}

type labeled struct {
	ref, label, comment string
	a, b                int64
}

func readPairs(file string) []labeled {
	f, err := os.Open(file)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		log.Fatal(err)
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[strings.TrimSpace(h)] = i
	}
	var out []labeled
	for _, r := range recs[1:] {
		l := strings.ToLower(strings.TrimSpace(r[col["label"]]))
		if l != "yes" && l != "no" {
			continue
		}
		ref := r[col["pair"]]
		as, bs, _ := strings.Cut(ref, "-")
		a, _ := strconv.ParseInt(as, 10, 64)
		b, _ := strconv.ParseInt(bs, 10, 64)
		out = append(out, labeled{ref, l, r[col["comment"]], a, b})
	}
	return out
}

// calibrate: объединяем пару, если сходство не ниже порога. Точность —
// доля пар «одно событие» среди объединенных, полнота — доля объединенных
// среди пар «одно событие». Рекомендуем самый низкий порог с точностью
// не ниже заданной: ошибочных объединений не больше 10%, а полнота максимальна.
func calibrate(model string, rows []labeled, vecs map[int64][]float32, minPrecision float64) {
	type pt struct {
		sim float32
		yes bool
	}
	var pts []pt
	yes := 0
	for _, r := range rows {
		va, vb := vecs[r.a], vecs[r.b]
		if va == nil || vb == nil {
			continue
		}
		pts = append(pts, pt{poc.Dot(va, vb), r.label == "yes"})
		if r.label == "yes" {
			yes++
		}
	}
	fmt.Printf("\n%s: размеченных пар %d, одно событие %d\n", model, len(pts), yes)
	if len(pts) == 0 || yes == 0 {
		return
	}
	fmt.Println("  порог  точность  полнота  верно")
	best := -1.0
	for t := 0.40; t < 0.96; t += 0.01 {
		tp, fp, correct := 0, 0, 0
		for _, p := range pts {
			merged := float64(p.sim) >= t
			switch {
			case merged && p.yes:
				tp++
			case merged:
				fp++
			}
			if merged == p.yes {
				correct++
			}
		}
		prec := 1.0
		if tp+fp > 0 {
			prec = float64(tp) / float64(tp+fp)
		}
		rec := float64(tp) / float64(yes)
		if best < 0 && prec >= minPrecision && tp > 0 {
			best = t
		}
		if int(t*100+0.5)%5 == 0 || best == t {
			mark := ""
			if best == t {
				mark = "  <- рекомендуемый"
			}
			fmt.Printf("  %.2f   %5.0f%%   %5.0f%%   %2d/%d%s\n", t, prec*100, rec*100, correct, len(pts), mark)
		}
	}
	if best < 0 {
		fmt.Printf("  точности %.0f%% нет ни при каком пороге\n", minPrecision*100)
	}
}
