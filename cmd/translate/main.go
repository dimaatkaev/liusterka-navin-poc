// translate — перевод пересказа легкой моделью (день 3). Оригинал пересказа
// на английском, поэтому переводим на белорусский и русский. Переводим только
// утверждения, оставленные судьей, и только у пересказов, где судья решил
// все утверждения: так устроен и продукт. Утверждение перевода сохраняет
// номер, статью и цитату оригинала. Уже переведенное пропускаем.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	"liusterka/poc/internal/poc"
)

var langName = map[string]string{
	"be": "Belarusian (standard official orthography)",
	"ru": "Russian",
}

const system = `You translate statements of a news summary from English. Answer with JSON only.
Translate each numbered statement into %s as one sentence. Keep the meaning, names, numbers and dates exactly,
do not add or drop anything. Write names of people and places as the press in that language usually does.
Format: {"translations": [{"n": 1, "text": "..."}]}`

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"translations": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n":    map[string]any{"type": "integer"},
					"text": map[string]any{"type": "string"},
				},
				"required": []string{"n", "text"},
			},
		},
	},
	"required": []string{"translations"},
}

type stmt struct {
	idx        int
	text       string
	articleID  sql.NullInt64
	quote      string
	quoteFound sql.NullBool
}

func main() {
	poc.LoadEnv(".env")
	dbPath := flag.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	model := flag.String("model", poc.Env("MODEL_TRANSLATE", "qwen3.5:9b"), "модель перевода")
	langs := flag.String("langs", "be,ru", "языки перевода")
	flag.Parse()
	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	ol := poc.NewOllama()

	type job struct {
		sumID, storyID int64
		lang           string
	}
	var jobs []job
	for _, lang := range strings.Split(*langs, ",") {
		rows, err := db.Query(`
			SELECT su.id, su.story_id FROM summaries su
			WHERE su.original_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM statements st WHERE st.summary_id = su.id AND st.judge_verdict IS NULL)
			AND NOT EXISTS (SELECT 1 FROM summaries t WHERE t.original_id = su.id AND t.lang = ?)
			ORDER BY su.id`, lang)
		if err != nil {
			log.Fatal(err)
		}
		for rows.Next() {
			j := job{lang: lang}
			if err := rows.Scan(&j.sumID, &j.storyID); err != nil {
				log.Fatal(err)
			}
			jobs = append(jobs, j)
		}
		rows.Close()
	}
	log.Printf("%s: %d переводов", *model, len(jobs))

	start := time.Now()
	batch := "translate-" + start.UTC().Format("20060102T150405")
	var failed, tin, tout int
	for i, j := range jobs {
		st, err := kept(db, j.sumID)
		if err != nil {
			log.Fatal(err)
		}
		if len(st) == 0 {
			continue
		}
		var b strings.Builder
		for k, s := range st {
			fmt.Fprintf(&b, "%d. %s\n", k+1, s.text)
		}
		t0 := time.Now()
		res, err := ol.Chat(*model, fmt.Sprintf(system, langName[j.lang]), b.String(), schema, 8192)
		var r struct {
			Translations []struct {
				N    int    `json:"n"`
				Text string `json:"text"`
			} `json:"translations"`
		}
		if err == nil {
			if jerr := poc.ParseJSON(res.Content, &r); jerr != nil {
				err = fmt.Errorf("json: %v", jerr)
			}
		}
		poc.LogCall(db, "translate", *model, batch, fmt.Sprintf("summary %d %s", j.sumID, j.lang), res.In, res.Out, t0, err)
		tin, tout = tin+res.In, tout+res.Out
		if err != nil {
			failed++
			log.Printf("summary %d %s: %v", j.sumID, j.lang, err)
			continue
		}
		text := map[int]string{}
		for _, t := range r.Translations {
			text[t.N] = t.Text
		}
		if err := save(db, j.storyID, j.sumID, j.lang, *model, st, text); err != nil {
			log.Fatal(err)
		}
		if (i+1)%20 == 0 || i+1 == len(jobs) {
			el := time.Since(start)
			log.Printf("%d/%d за %s (%.1f с/перевод), ошибок %d, токены %d → %d",
				i+1, len(jobs), el.Round(time.Second), el.Seconds()/float64(i+1), failed, tin, tout)
		}
	}
	log.Printf("готово за %s", time.Since(start).Round(time.Second))
}

func kept(db *sql.DB, sumID int64) ([]stmt, error) {
	rows, err := db.Query(`SELECT idx, text, article_id, coalesce(quote, ''), quote_found FROM statements
		WHERE summary_id = ? AND removed = 0 ORDER BY idx`, sumID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stmt
	for rows.Next() {
		var s stmt
		if err := rows.Scan(&s.idx, &s.text, &s.articleID, &s.quote, &s.quoteFound); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// save пишет перевод. Пропущенное моделью утверждение сохраняем пустым:
// судья отметит его как неподтвержденное, а пропуск попадет в метрики.
func save(db *sql.DB, storyID, origID int64, lang, model string, st []stmt, text map[int]string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO summaries (story_id, original_id, lang, model, created_at) VALUES (?, ?, ?, ?, ?)`,
		storyID, origID, lang, model, time.Now().UTC().Format(poc.TimeFmt))
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	for k, s := range st {
		if _, err := tx.Exec(`INSERT INTO statements (summary_id, idx, text, article_id, quote, quote_found) VALUES (?, ?, ?, ?, ?, ?)`,
			id, s.idx, text[k+1], s.articleID, s.quote, s.quoteFound); err != nil {
			return err
		}
	}
	return tx.Commit()
}
