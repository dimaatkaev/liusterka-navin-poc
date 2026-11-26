// extract — извлечение легкой моделью (день 2, ночью): тема, суть в 1–2
// предложениях и 3–5 фактов, у каждого — точная цитата из статьи.
// Берем статьи случайных историй с 2+ источниками из выбранного прогона:
// пересказ в день 3 строится только для них. На M1 Pro статья занимает
// ~50 с, поэтому не все истории, а -stories штук и не больше -per-story
// статей на историю, сначала по одной от источника, ближайшие к центру.
// Статьи истории идут подряд, чтобы при остановке готовые истории были
// полными. Уже обработанные статьи пропускаем: запуск можно повторять.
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

const system = `You extract facts from one news article. Answer with JSON only.
- topic: 2-6 words in English.
- essence: what happened, 1-2 sentences in English.
- facts: the 3-5 most important facts of the article. For each fact:
  - text: the fact in English, one sentence;
  - quote: an exact fragment of the article text that supports the fact, 5-30 words,
    copied character by character in the original language. Do not translate,
    paraphrase, shorten or join separate pieces.
Use only the article, no outside knowledge. If the article is a short teaser, give fewer facts.
Format: {"topic": "...", "essence": "...", "facts": [{"text": "...", "quote": "..."}]}`

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"topic":   map[string]any{"type": "string"},
		"essence": map[string]any{"type": "string"},
		"facts": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text":  map[string]any{"type": "string"},
					"quote": map[string]any{"type": "string"},
				},
				"required": []string{"text", "quote"},
			},
		},
	},
	"required": []string{"topic", "essence", "facts"},
}

type fact struct {
	Text       string `json:"text"`
	Quote      string `json:"quote"`
	QuoteFound bool   `json:"quote_found"`
}

type result struct {
	Topic   string `json:"topic"`
	Essence string `json:"essence"`
	Facts   []fact `json:"facts"`
}

func main() {
	poc.LoadEnv(".env")
	dbPath := flag.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	run := flag.String("run", "", "прогон историй, например qwen3-embedding:0.6b@0.75")
	model := flag.String("model", poc.Env("MODEL_EXTRACT", "qwen3.5:9b"), "модель извлечения")
	minSources := flag.Int("min-sources", 2, "только истории с таким числом источников")
	maxRunes := flag.Int("max-text", 6000, "обрезать текст статьи до стольких символов")
	nStories := flag.Int("stories", 120, "случайных историй")
	perStory := flag.Int("per-story", 8, "не больше статей на историю")
	limit := flag.Int("limit", 0, "не больше статей за запуск (0 — все)")
	flag.Parse()
	if *run == "" {
		log.Fatal("нужен -run")
	}

	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	ol := poc.NewOllama()

	// Истории — случайные, но воспроизводимые: по хешу id.
	rows, err := db.Query(`
		WITH picked AS (
			SELECT id FROM stories WHERE run = ? AND source_count >= ?
			ORDER BY (id * 2654435761) % 4294967296 LIMIT ?),
		ranked AS (
			SELECT sa.story_id, a.id, a.title, s.name, coalesce(a.text, a.summary, '') AS text,
				row_number() OVER (PARTITION BY sa.story_id, a.source_id ORDER BY sa.similarity DESC) AS src_rank,
				sa.similarity
			FROM picked p
			JOIN story_articles sa ON sa.story_id = p.id
			JOIN articles a ON a.id = sa.article_id
			JOIN sources s ON s.id = a.source_id),
		chosen AS (
			SELECT *, row_number() OVER (PARTITION BY story_id ORDER BY src_rank, similarity DESC) AS k FROM ranked)
		SELECT c.id, c.title, c.name, c.text FROM chosen c
		WHERE c.k <= ? AND NOT EXISTS (SELECT 1 FROM extractions e WHERE e.article_id = c.id)
		ORDER BY (c.story_id * 2654435761) % 4294967296, c.k`, *run, *minSources, *nStories, *perStory)
	if err != nil {
		log.Fatal(err)
	}
	type art struct {
		id                  int64
		title, source, text string
	}
	var todo []art
	for rows.Next() {
		var a art
		if err := rows.Scan(&a.id, &a.title, &a.source, &a.text); err != nil {
			log.Fatal(err)
		}
		todo = append(todo, a)
	}
	rows.Close()
	if *limit > 0 && len(todo) > *limit {
		todo = todo[:*limit]
	}
	log.Printf("%s: %d статей без извлечения в прогоне %s", *model, len(todo), *run)

	start := time.Now()
	batch := "extract-" + start.UTC().Format("20060102T150405")
	var facts, found, failed, tin, tout int
	format := any(schema)
	for i, a := range todo {
		text := poc.Truncate(a.text, *maxRunes)
		user := fmt.Sprintf("Source: %s\nTitle: %s\n\nArticle:\n%s", a.source, a.title, text)
		t0 := time.Now()
		res, err := ol.Chat(*model, system, user, format, 8192)
		if poc.ErrNoStructured(err) {
			// Схема описана и в системном промпте, поэтому дальше просто разбираем ответ.
			log.Printf("%s: ответ по схеме недоступен, разбираем JSON из текста", *model)
			format = nil
			res, err = ol.Chat(*model, system, user, nil, 8192)
		}
		var r result
		if err == nil {
			if jerr := poc.ParseJSON(res.Content, &r); jerr != nil {
				err = fmt.Errorf("json: %v; конец ответа: %q", jerr, tail(res.Content, 300))
			}
		}
		poc.LogCall(db, "extract", *model, batch, fmt.Sprint(a.id), res.In, res.Out, t0, err)
		tin, tout = tin+res.In, tout+res.Out
		if err != nil {
			failed++
			log.Printf("article %d: %v", a.id, err)
			continue
		}
		body := poc.Norm(a.title + "\n" + a.text)
		for j := range r.Facts {
			r.Facts[j].QuoteFound = strings.Contains(body, poc.Norm(r.Facts[j].Quote))
			facts++
			if r.Facts[j].QuoteFound {
				found++
			}
		}
		fj, _ := json.Marshal(r.Facts)
		if err := save(db, a.id, *model, r, string(fj)); err != nil {
			log.Fatal(err)
		}
		if (i+1)%20 == 0 || i+1 == len(todo) {
			el := time.Since(start)
			log.Printf("%d/%d за %s (%.1f с/статья), фактов %d, цитата найдена %.0f%%, ошибок %d, токены %d → %d",
				i+1, len(todo), el.Round(time.Second), el.Seconds()/float64(i+1), facts,
				100*float64(found)/float64(max(facts, 1)), failed, tin, tout)
		}
	}
	log.Printf("готово: %d статей за %s", len(todo), time.Since(start).Round(time.Second))
}

func save(db *sql.DB, id int64, model string, r result, facts string) error {
	_, err := db.Exec(`INSERT OR REPLACE INTO extractions (article_id, model, topic, essence, facts_json) VALUES (?, ?, ?, ?, ?)`,
		id, model, r.Topic, r.Essence, facts)
	return err
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
