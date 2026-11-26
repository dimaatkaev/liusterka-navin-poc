// embed — смысловые векторы статей (день 2).
// Вектор строим по заголовку и началу текста: этого хватает, чтобы узнать
// событие, и так дешевле. Считаем только статьи, у которых еще нет вектора
// этой модели, поэтому команду можно запускать повторно по мере сбора.
package main

import (
	"flag"
	"fmt"
	"log"
	"time"

	"liusterka/poc/internal/poc"
)

// qwen3-embedding лучше работает с инструкцией. Даем ее обеим статьям пары:
// сравнение симметричное.
const instruct = "Instruct: Identify the specific news event this article reports on\nQuery: "

func main() {
	poc.LoadEnv(".env")
	dbPath := flag.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	model := flag.String("model", poc.Env("EMBED_MODEL", "qwen3-embedding:0.6b"), "модель векторов")
	batch := flag.Int("batch", 32, "статей в одном запросе")
	leadRunes := flag.Int("lead", 1000, "символов текста после заголовка")
	flag.Parse()

	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	ol := poc.NewOllama()

	type art struct {
		id    int64
		input string
	}
	rows, err := db.Query(`SELECT a.id, a.title, coalesce(a.text, a.summary, '') FROM articles a
		WHERE NOT EXISTS (SELECT 1 FROM embeddings e WHERE e.article_id = a.id AND e.model = ?)
		ORDER BY a.id`, *model)
	if err != nil {
		log.Fatal(err)
	}
	var todo []art
	for rows.Next() {
		var a art
		var title, text string
		if err := rows.Scan(&a.id, &title, &text); err != nil {
			log.Fatal(err)
		}
		a.input = instruct + poc.Lead(title, text, *leadRunes)
		todo = append(todo, a)
	}
	rows.Close()
	log.Printf("%s: %d статей без вектора", *model, len(todo))

	start, tokens := time.Now(), 0
	runID := "embed-" + start.UTC().Format("20060102T150405")
	for i := 0; i < len(todo); i += *batch {
		part := todo[i:min(i+*batch, len(todo))]
		in := make([]string, len(part))
		for j, a := range part {
			in[j] = a.input
		}
		t0 := time.Now()
		vecs, n, err := ol.Embed(*model, in)
		poc.LogCall(db, "embed", *model, runID, fmt.Sprintf("%d-%d", part[0].id, part[len(part)-1].id), n, 0, t0, err)
		if err != nil {
			log.Fatal(err)
		}
		tokens += n
		tx, err := db.Begin()
		if err != nil {
			log.Fatal(err)
		}
		for j, a := range part {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO embeddings (article_id, model, dim, vec) VALUES (?, ?, ?, ?)`,
				a.id, *model, len(vecs[j]), poc.EncodeVec(vecs[j])); err != nil {
				log.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			log.Fatal(err)
		}
		if done := i + len(part); done%(*batch*20) < *batch || done == len(todo) {
			el := time.Since(start)
			log.Printf("%d/%d, %d ток., %.0f ток/с, %s", done, len(todo), tokens,
				float64(tokens)/el.Seconds(), el.Round(time.Second))
		}
	}
	fmt.Println("готово:", len(todo), "статей,", tokens, "токенов,", time.Since(start).Round(time.Second))
}
