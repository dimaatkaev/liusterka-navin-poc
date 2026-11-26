// sheet — таблицы ручной разметки дня 4 и их импорт в labels.
//
//	sheet export — 300 случайных утверждений оригинала в labels/statements.csv
//	               и по 100 переведенных на язык в labels/translations.csv.
//	               Решение судьи и проверку цитаты кодом в файл не пишем, чтобы
//	               не подсказывать. Утверждения, цитаты и фрагменты статей
//	               не на русском переводим на русский заранее
//	               (labels/quotes-ru.json): разметчик читает не все языки.
//	sheet stories — 200 случайных историй с 2+ статьями в labels/stories.csv:
//	               все ли статьи об одном событии (yes/no).
//	sheet import — разметку из файлов в labels: у утверждений и переводов
//	               yes, partial, no становятся supported, partial, unsupported.
package main

import (
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"

	"liusterka/poc/internal/poc"
)

var (
	stmtHeader  = []string{"id", "label", "comment", "statement", "statement_ru", "source", "lang", "title", "quote", "quote_ru", "context", "context_ru", "url"}
	transHeader = []string{"id", "lang", "label", "comment", "original", "translation"}
	storyHeader = []string{"id", "label", "comment", "articles", "sources", "text"}
	verdict     = map[string]string{"yes": "supported", "partial": "partial", "no": "unsupported"}
)

func main() {
	poc.LoadEnv(".env")
	if len(os.Args) < 2 {
		log.Fatal("usage: sheet export|import [flags]")
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	dbPath := fs.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	stmtFile := fs.String("statements", "labels/statements.csv", "файл утверждений")
	transFile := fs.String("translations", "labels/translations.csv", "файл переводов")
	storyFile := fs.String("stories", "labels/stories.csv", "файл историй")
	run := fs.String("run", "qwen3-embedding:0.6b@0.93", "stories: прогон историй")
	ns := fs.Int("ns", 200, "stories: историй")
	quotesRu := fs.String("quotes-ru", "labels/quotes-ru.json", "export: переводы на русский, {id: {statement_ru, quote_ru, context_ru}}")
	n := fs.Int("n", 300, "export: утверждений оригинала")
	nt := fs.Int("nt", 100, "export: переводов на язык")
	seed := fs.Uint64("seed", 4, "export: зерно случайного выбора")
	force := fs.Bool("force", false, "export: перезаписать файлы, даже если они есть")
	fs.Parse(args)

	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	switch cmd {
	case "export":
		for _, f := range []string{*stmtFile, *transFile} {
			if _, err := os.Stat(f); err == nil && !*force {
				log.Fatalf("%s уже есть, в нем может быть разметка; -force, чтобы перезаписать", f)
			}
		}
		rng := rand.New(rand.NewPCG(*seed, 0))
		ru := map[string]ruText{}
		if b, err := os.ReadFile(*quotesRu); err == nil {
			if err := json.Unmarshal(b, &ru); err != nil {
				log.Fatal(err)
			}
		}
		exportStatements(db, rng, *n, ru, *stmtFile)
		exportTranslations(db, rng, *nt, *transFile)
	case "stories":
		if _, err := os.Stat(*storyFile); err == nil && !*force {
			log.Fatalf("%s уже есть, в нем может быть разметка; -force, чтобы перезаписать", *storyFile)
		}
		exportStories(db, rand.New(rand.NewPCG(*seed, 1)), *run, *ns, *storyFile)
	case "import":
		now := time.Now().UTC().Format(poc.TimeFmt)
		total := 0
		for kind, file := range map[string]string{"statement": *stmtFile, "translation": *transFile, "story": *storyFile} {
			if _, err := os.Stat(file); err != nil {
				continue
			}
			for _, r := range readLabels(file, kind == "story") {
				if _, err := db.Exec(`INSERT INTO labels (kind, ref_id, label, comment, labeled_at) VALUES (?, ?, ?, ?, ?)
					ON CONFLICT (kind, ref_id) DO UPDATE SET label = excluded.label, comment = excluded.comment, labeled_at = excluded.labeled_at`,
					kind, r[0], r[1], r[2], now); err != nil {
					log.Fatal(err)
				}
				total++
			}
		}
		fmt.Println("записано меток:", total)
	default:
		log.Fatalf("неизвестная команда %q", cmd)
	}
}

// ruText — перевод утверждения, цитаты и фрагмента статьи на русский.
type ruText struct {
	Statement string `json:"statement_ru"`
	Quote     string `json:"quote_ru"`
	Context   string `json:"context_ru"`
}

func exportStatements(db *sql.DB, rng *rand.Rand, n int, ru map[string]ruText, file string) {
	rows, err := db.Query(`
		SELECT st.id, st.text, s.name, coalesce(a.lang, ''), a.title, coalesce(st.quote, ''),
			coalesce(a.text, a.summary, ''), a.url
		FROM statements st
		JOIN summaries su ON su.id = st.summary_id AND su.original_id IS NULL
		LEFT JOIN articles a ON a.id = st.article_id
		LEFT JOIN sources s ON s.id = a.source_id
		ORDER BY st.id`)
	if err != nil {
		log.Fatal(err)
	}
	var all [][]string
	for rows.Next() {
		var id int64
		var text, source, lang, title, quote, body, url sql.NullString
		if err := rows.Scan(&id, &text, &source, &lang, &title, &quote, &body, &url); err != nil {
			log.Fatal(err)
		}
		ids := strconv.FormatInt(id, 10)
		all = append(all, []string{ids, "", "", text.String, ru[ids].Statement, source.String, lang.String, title.String,
			quote.String, ru[ids].Quote, context(body.String, quote.String, 300), ru[ids].Context, url.String})
	}
	rows.Close()
	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	write(file, stmtHeader, all[:min(n, len(all))])
	fmt.Printf("%d утверждений в %s; label — yes (подтверждается), partial (частично), no (не подтверждается)\n", min(n, len(all)), file)
}

func exportTranslations(db *sql.DB, rng *rand.Rand, n int, file string) {
	rows, err := db.Query(`
		SELECT st.id, su.lang, o.text, st.text
		FROM statements st
		JOIN summaries su ON su.id = st.summary_id AND su.original_id IS NOT NULL
		JOIN statements o ON o.summary_id = su.original_id AND o.idx = st.idx
		ORDER BY su.lang, st.id`)
	if err != nil {
		log.Fatal(err)
	}
	byLang := map[string][][]string{}
	var langs []string
	for rows.Next() {
		var id int64
		var lang, orig, text string
		if err := rows.Scan(&id, &lang, &orig, &text); err != nil {
			log.Fatal(err)
		}
		if byLang[lang] == nil {
			langs = append(langs, lang)
		}
		byLang[lang] = append(byLang[lang], []string{strconv.FormatInt(id, 10), lang, "", "", orig, text})
	}
	rows.Close()
	var out [][]string
	for _, l := range langs {
		recs := byLang[l]
		rng.Shuffle(len(recs), func(i, j int) { recs[i], recs[j] = recs[j], recs[i] })
		out = append(out, recs[:min(n, len(recs))]...)
	}
	write(file, transHeader, out)
	fmt.Printf("%d переводов в %s (%v); label — yes (смысл совпадает), partial (мелкое отличие), no (смысл искажен)\n", len(out), file, langs)
}

// context — фрагмент статьи вокруг цитаты: хватает, чтобы проверить утверждение
// без открытия ссылки. Если цитату не нашли, начало статьи.
func context(body, quote string, around int) string {
	body = poc.Plain(body)
	r := []rune(body)
	lower := []rune(strings.ToLower(body))
	q := []rune(poc.Norm(quote))
	at := -1
	if len(q) > 0 {
		at = indexRunes(lower, q)
	}
	if at < 0 {
		return string(r[:min(2*around, len(r))]) + "…"
	}
	from, to := max(0, at-around), min(len(r), at+len(q)+around)
	return "…" + string(r[from:to]) + "…"
}

func indexRunes(s, sub []rune) int {
	// strings.Index работает по байтам, а ToLower может менять длину в байтах,
	// поэтому ищем по рунам, чтобы позиция совпала с исходным текстом.
	for i := 0; i+len(sub) <= len(s); i++ {
		if string(s[i:i+len(sub)]) == string(sub) {
			return i
		}
	}
	return -1
}

func write(file string, header []string, recs [][]string) {
	f, err := os.Create(file)
	if err != nil {
		log.Fatal(err)
	}
	w := csv.NewWriter(f)
	w.Write(header)
	w.WriteAll(recs)
	if err := w.Error(); err != nil {
		log.Fatal(err)
	}
	f.Close()
}

// readLabels — размеченные строки файла: id, метка судейского вида, комментарий.
// У историй метка остается yes/no.
func readLabels(file string, yesNo bool) [][3]string {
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
	var out [][3]string
	for _, r := range recs[1:] {
		l := strings.ToLower(strings.TrimSpace(r[col["label"]]))
		v, ok := verdict[l]
		if yesNo {
			v, ok = l, l == "yes" || l == "no"
		}
		if !ok {
			continue
		}
		out = append(out, [3]string{r[col["id"]], v, r[col["comment"]]})
	}
	return out
}

// exportStories — статьи истории: источник, заголовок и начало текста,
// по порядку присоединения.
func exportStories(db *sql.DB, rng *rand.Rand, run string, n int, file string) {
	rows, err := db.Query(`SELECT id FROM stories WHERE run = ? AND article_count >= 2 ORDER BY id`, run)
	if err != nil {
		log.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			log.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	rng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	ids = ids[:min(n, len(ids))]
	var out [][]string
	for _, id := range ids {
		rows, err := db.Query(`
			SELECT s.name, a.title, coalesce(a.text, a.summary, '') FROM story_articles sa
			JOIN articles a ON a.id = sa.article_id JOIN sources s ON s.id = a.source_id
			WHERE sa.story_id = ? ORDER BY sa.added_at, a.id`, id)
		if err != nil {
			log.Fatal(err)
		}
		var b strings.Builder
		srcs := map[string]bool{}
		k := 0
		for rows.Next() {
			var src, title, text string
			if err := rows.Scan(&src, &title, &text); err != nil {
				log.Fatal(err)
			}
			k++
			srcs[src] = true
			fmt.Fprintf(&b, "[%d] %s: %s — %s\n", k, src, title, poc.Truncate(poc.Plain(text), 300))
		}
		rows.Close()
		out = append(out, []string{strconv.FormatInt(id, 10), "", "", strconv.Itoa(k), strconv.Itoa(len(srcs)), b.String()})
	}
	write(file, storyHeader, out)
	fmt.Printf("%d историй в %s; label — yes (все статьи об одном событии) или no\n", len(out), file)
}
