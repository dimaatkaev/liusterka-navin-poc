// cluster — объединение статей в истории (день 2).
// Статьи идут по времени публикации. Каждая присоединяется к ближайшей
// истории, обновленной за последние 72 ч, если косинусное сходство с центром
// истории не ниже порога, иначе создает новую историю. Так же будет работать
// и продукт: статья приходит одна, пересчета всех историй нет.
//
// Прогон (run) — модель и порог, например qwen3-embedding:0.6b@0.75.
// Повторный запуск с теми же параметрами заменяет прогон.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"sort"
	"time"

	"liusterka/poc/internal/poc"
)

type story struct {
	id       int64
	sum      []float32 // сумма векторов статей
	centroid []float32 // нормированная сумма
	created  time.Time
	updated  time.Time
	articles []poc.Article
	sims     []float32
	sources  map[int64]bool
}

func (s *story) add(a poc.Article, v []float32, sim float32) {
	if s.sum == nil {
		s.sum = make([]float32, len(v))
		s.centroid = make([]float32, len(v))
		s.sources = map[int64]bool{}
		s.created = a.Time
	}
	for i, x := range v {
		s.sum[i] += x
	}
	copy(s.centroid, s.sum)
	poc.Normalize(s.centroid)
	if a.Time.After(s.updated) {
		s.updated = a.Time
	}
	s.articles = append(s.articles, a)
	s.sims = append(s.sims, sim)
	s.sources[a.SourceID] = true
}

func main() {
	poc.LoadEnv(".env")
	dbPath := flag.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	model := flag.String("model", poc.Env("EMBED_MODEL", "qwen3-embedding:0.6b"), "модель векторов")
	threshold := flag.Float64("threshold", 0.75, "порог сходства со центром истории")
	window := flag.Duration("window", 72*time.Hour, "история принимает статьи, пока обновлялась не раньше")
	dry := flag.Bool("dry", false, "только статистика, без записи в базу")
	flag.Parse()

	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	vecs, err := poc.LoadVecs(db, *model)
	if err != nil {
		log.Fatal(err)
	}
	all, err := poc.LoadArticles(db, 0)
	if err != nil {
		log.Fatal(err)
	}
	var arts []poc.Article
	for _, a := range all {
		if vecs[a.ID] != nil {
			arts = append(arts, a)
		}
	}
	sort.Slice(arts, func(i, j int) bool {
		if !arts[i].Time.Equal(arts[j].Time) {
			return arts[i].Time.Before(arts[j].Time)
		}
		return arts[i].ID < arts[j].ID
	})

	thr := float32(*threshold)
	var stories, active []*story
	for _, a := range arts {
		v := vecs[a.ID]
		// Истории, которые не обновлялись дольше окна, больше не принимают статьи.
		live := active[:0]
		for _, s := range active {
			if a.Time.Sub(s.updated) <= *window {
				live = append(live, s)
			}
		}
		active = live
		var best *story
		var bestSim float32 = -1
		for _, s := range active {
			if sim := poc.Dot(v, s.centroid); sim > bestSim {
				best, bestSim = s, sim
			}
		}
		if best == nil || bestSim < thr {
			best, bestSim = &story{}, 1
			stories = append(stories, best)
			active = append(active, best)
		}
		best.add(a, v, bestSim)
	}

	run := fmt.Sprintf("%s@%.2f", *model, *threshold)
	report(run, arts, stories)
	if *dry {
		return
	}
	if err := save(db, run, stories); err != nil {
		log.Fatal(err)
	}
	fmt.Println("записан прогон", run)
}

func report(run string, arts []poc.Article, stories []*story) {
	multi, multiSrc, inMulti := 0, 0, 0
	type day struct{ stories, multiSrc, articles int }
	days := map[string]*day{}
	for _, s := range stories {
		d := days[s.created.Format("2006-01-02")]
		if d == nil {
			d = &day{}
			days[s.created.Format("2006-01-02")] = d
		}
		d.stories++
		d.articles += len(s.articles)
		if len(s.articles) > 1 {
			multi++
		}
		if len(s.sources) > 1 {
			multiSrc++
			inMulti += len(s.articles)
			d.multiSrc++
		}
	}
	fmt.Printf("прогон %s: статей %d, историй %d, из них с 2+ статьями %d, с 2+ источниками %d (%d статей)\n",
		run, len(arts), len(stories), multi, multiSrc, inMulti)
	var keys []string
	for k := range days {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Println("по дню создания истории: день, историй, с 2+ источниками, статей")
	for _, k := range keys {
		d := days[k]
		fmt.Printf("  %s  %5d  %5d  %6d\n", k, d.stories, d.multiSrc, d.articles)
	}

	big := append([]*story(nil), stories...)
	sort.Slice(big, func(i, j int) bool { return len(big[i].articles) > len(big[j].articles) })
	fmt.Println("крупнейшие истории (слишком крупные — признак низкого порога):")
	for _, s := range big[:min(12, len(big))] {
		fmt.Printf("  %3d статей, %2d источников: %.90s\n", len(s.articles), len(s.sources), s.articles[0].Title)
	}
}

func save(db *sql.DB, run string, stories []*story) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM story_articles WHERE story_id IN (SELECT id FROM stories WHERE run = ?)`, run); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM stories WHERE run = ?`, run); err != nil {
		return err
	}
	for _, s := range stories {
		res, err := tx.Exec(`INSERT INTO stories (run, created_at, updated_at, centroid, article_count, source_count) VALUES (?, ?, ?, ?, ?, ?)`,
			run, s.created.UTC().Format(poc.TimeFmt), s.updated.UTC().Format(poc.TimeFmt), poc.EncodeVec(s.centroid), len(s.articles), len(s.sources))
		if err != nil {
			return err
		}
		s.id, _ = res.LastInsertId()
		for i, a := range s.articles {
			if _, err := tx.Exec(`INSERT INTO story_articles (story_id, article_id, similarity, added_at) VALUES (?, ?, ?, ?)`,
				s.id, a.ID, s.sims[i], a.Time.UTC().Format(poc.TimeFmt)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
