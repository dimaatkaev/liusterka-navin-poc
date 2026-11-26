// summarize — пересказ истории средней моделью (день 3): 5–8 утверждений
// на английском, у каждого — статья и дословная цитата. Вход — факты из
// извлечения дня 2, только с найденной в статье цитатой: модель пересказа
// статей целиком не видит. После ответа код проверяет каждую цитату по
// тексту статьи. Берем истории прогона с извлечениями из 2+ источников,
// в том же случайном порядке, что и extract. Уже пересказанные пропускаем.
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	"liusterka/poc/internal/poc"
)

const system = `You write a neutral news summary of one story from facts extracted from several articles.
Answer with JSON only.
- statements: 5-8 statements that together tell what happened, most important first.
  If there are few facts, give fewer statements. For each statement:
  - text: one sentence in English;
  - article_id: the id of the article that supports the statement;
  - quote: one quote of that article copied character by character from the input. Do not change it.
- Each statement must follow from its quote and the facts of its article. Do not add outside knowledge,
  do not merge facts of different articles into one statement.
- If sources disagree, say so and attribute each version ("According to <source>, ...").
Format: {"statements": [{"text": "...", "article_id": 123, "quote": "..."}]}`

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"statements": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text":       map[string]any{"type": "string"},
					"article_id": map[string]any{"type": "integer"},
					"quote":      map[string]any{"type": "string"},
				},
				"required": []string{"text", "article_id", "quote"},
			},
		},
	},
	"required": []string{"statements"},
}

type fact struct {
	Text       string `json:"text"`
	Quote      string `json:"quote"`
	QuoteFound bool   `json:"quote_found"`
}

type article struct {
	id                    int64
	source, title, text   string
	topic, essence, facts string
}

type statement struct {
	Text      string `json:"text"`
	ArticleID int64  `json:"article_id"`
	Quote     string `json:"quote"`
}

func main() {
	poc.LoadEnv(".env")
	dbPath := flag.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	run := flag.String("run", "", "прогон историй, например qwen3-embedding:0.6b@0.93")
	model := flag.String("model", poc.Env("MODEL_SUMMARIZE", "qwen3.6:27b"), "модель пересказа")
	nStories := flag.Int("stories", 100, "не больше историй")
	flag.Parse()
	if *run == "" {
		log.Fatal("нужен -run")
	}
	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	ol := poc.NewOllama()

	// Порядок историй — тот же хеш id, что в extract.
	rows, err := db.Query(`
		SELECT s.id FROM stories s
		JOIN story_articles sa ON sa.story_id = s.id
		JOIN extractions e ON e.article_id = sa.article_id
		JOIN articles a ON a.id = sa.article_id
		WHERE s.run = ?
		GROUP BY s.id HAVING count(DISTINCT a.source_id) >= 2
		ORDER BY (s.id * 2654435761) % 4294967296 LIMIT ?`, *run, *nStories)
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

	start := time.Now()
	batch := "summarize-" + start.UTC().Format("20060102T150405")
	var done, stmts, found, failed, tin, tout int
	for _, sid := range ids {
		var n int
		db.QueryRow(`SELECT count(*) FROM summaries WHERE story_id = ? AND original_id IS NULL AND model = ?`, sid, *model).Scan(&n)
		if n > 0 {
			continue
		}
		arts, err := loadArticles(db, sid)
		if err != nil {
			log.Fatal(err)
		}
		user := prompt(arts)
		t0 := time.Now()
		res, err := ol.Chat(*model, system, user, schema, 16384)
		var r struct {
			Statements []statement `json:"statements"`
		}
		if err == nil {
			if jerr := poc.ParseJSON(res.Content, &r); jerr != nil {
				err = fmt.Errorf("json: %v", jerr)
			} else if len(r.Statements) == 0 {
				err = fmt.Errorf("нет утверждений")
			}
		}
		poc.LogCall(db, "summarize", *model, batch, fmt.Sprint(sid), res.In, res.Out, t0, err)
		tin, tout = tin+res.In, tout+res.Out
		if err != nil {
			failed++
			log.Printf("story %d: %v", sid, err)
			continue
		}
		// Проверка цитат кодом: статья из этой истории и цитата есть в ее тексте.
		byID := map[int64]article{}
		for _, a := range arts {
			byID[a.id] = a
		}
		ok := make([]bool, len(r.Statements))
		for i, s := range r.Statements {
			if a, in := byID[s.ArticleID]; in && s.Quote != "" {
				ok[i] = strings.Contains(poc.Norm(a.title+"\n"+a.text), poc.Norm(s.Quote))
			}
			stmts++
			if ok[i] {
				found++
			}
		}
		if err := save(db, sid, *model, r.Statements, ok, byID); err != nil {
			log.Fatal(err)
		}
		done++
		el := time.Since(start)
		log.Printf("story %d: %d статей, %d утверждений; всего %d историй за %s (%.0f с/история), цитата найдена %.0f%%, ошибок %d, токены %d → %d",
			sid, len(arts), len(r.Statements), done, el.Round(time.Second), el.Seconds()/float64(done),
			100*float64(found)/float64(max(stmts, 1)), failed, tin, tout)
	}
	log.Printf("готово: %d историй за %s", done, time.Since(start).Round(time.Second))
}

func loadArticles(db *sql.DB, sid int64) ([]article, error) {
	rows, err := db.Query(`
		SELECT a.id, s.name, a.title, coalesce(a.text, a.summary, ''), coalesce(e.topic, ''), coalesce(e.essence, ''), e.facts_json
		FROM story_articles sa
		JOIN articles a ON a.id = sa.article_id
		JOIN sources s ON s.id = a.source_id
		JOIN extractions e ON e.article_id = a.id
		WHERE sa.story_id = ? ORDER BY sa.similarity DESC`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []article
	for rows.Next() {
		var a article
		if err := rows.Scan(&a.id, &a.source, &a.title, &a.text, &a.topic, &a.essence, &a.facts); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// prompt — статьи истории с фактами; факты без найденной цитаты не даем.
func prompt(arts []article) string {
	var b strings.Builder
	for _, a := range arts {
		var facts []fact
		json.Unmarshal([]byte(a.facts), &facts)
		fmt.Fprintf(&b, "Article %d\nSource: %s\nTitle: %s\nEssence: %s\nFacts:\n", a.id, a.source, a.title, a.essence)
		for _, f := range facts {
			if f.QuoteFound {
				fmt.Fprintf(&b, "- %s\n  quote: %s\n", f.Text, f.Quote)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func save(db *sql.DB, sid int64, model string, st []statement, ok []bool, byID map[int64]article) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO summaries (story_id, lang, model, created_at) VALUES (?, 'en', ?, ?)`,
		sid, model, time.Now().UTC().Format(poc.TimeFmt))
	if err != nil {
		return err
	}
	sumID, _ := res.LastInsertId()
	for i, s := range st {
		// Ссылка на статью не из истории — ошибка модели; article_id не пишем, иначе нарушим ключ.
		var aid any
		if _, in := byID[s.ArticleID]; in {
			aid = s.ArticleID
		}
		if _, err := tx.Exec(`INSERT INTO statements (summary_id, idx, text, article_id, quote, quote_found) VALUES (?, ?, ?, ?, ?, ?)`,
			sumID, i, s.Text, aid, s.Quote, ok[i]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
