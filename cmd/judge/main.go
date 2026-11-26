// judge — судья другого семейства (день 3) проверяет утверждения без решения.
// Оригинал: утверждения сверяем с полным текстом статьи, одним вызовом все
// утверждения пересказа по одной статье. Перевод: каждый переведенный
// пересказ сверяем с английским оригиналом. Неподтвержденное помечаем
// removed = 1, частично подтвержденное оставляем. Запускаем после summarize
// и еще раз после translate: берет только утверждения без решения.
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

const systemOriginal = `You check statements of a news summary against the source article. Answer with JSON only.
For each numbered statement give a short reason, then the verdict:
- supported: the article states everything in the statement, including names, numbers, dates and who said what;
- partial: the main point is in the article, but a detail is missing, different or overstated;
- unsupported: the article does not say this or contradicts it.
Judge only by the article text, not by your own knowledge.
Format: {"verdicts": [{"n": 1, "reason": "...", "verdict": "supported"}]}`

const systemTranslation = `You check a translation of a news summary from English. Answer with JSON only.
For each numbered pair give a short reason, then the verdict:
- supported: the translation has the same meaning as the original, names and numbers are correct;
- partial: the meaning is the same, but a minor detail is lost, added or shifted;
- unsupported: the meaning is changed, a fact, name or number is wrong, or the text is not in the target language.
Format: {"verdicts": [{"n": 1, "reason": "...", "verdict": "supported"}]}`

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"verdicts": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n":       map[string]any{"type": "integer"},
					"reason":  map[string]any{"type": "string"},
					"verdict": map[string]any{"type": "string", "enum": []string{"supported", "partial", "unsupported"}},
				},
				"required": []string{"n", "reason", "verdict"},
			},
		},
	},
	"required": []string{"verdicts"},
}

var langName = map[string]string{"be": "Belarusian", "ru": "Russian", "en": "English"}

type stmt struct {
	id   int64
	text string
	orig string // для перевода — английский оригинал
}

// group — утверждения, которые судья проверяет одним вызовом.
type group struct {
	ref    string
	system string
	user   string
	stmts  []stmt
}

type verdicts struct {
	Verdicts []struct {
		N       int    `json:"n"`
		Reason  string `json:"reason"`
		Verdict string `json:"verdict"`
	} `json:"verdicts"`
}

func main() {
	poc.LoadEnv(".env")
	dbPath := flag.String("db", poc.Env("DB_PATH", "data/poc.db"), "база SQLite")
	model := flag.String("model", poc.Env("MODEL_JUDGE", "gemma3:12b"), "модель судьи")
	maxRunes := flag.Int("max-text", 8000, "обрезать текст статьи до стольких символов")
	flag.Parse()
	db, err := poc.OpenDB(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	ol := poc.NewOllama()

	// Ссылка не на статью истории — проверять не по чему, удаляем без судьи.
	if _, err := db.Exec(`UPDATE statements SET judge_model = 'code', judge_verdict = 'unsupported', removed = 1,
		judge_reason = 'нет статьи' WHERE judge_verdict IS NULL AND article_id IS NULL
		AND summary_id IN (SELECT id FROM summaries WHERE original_id IS NULL)`); err != nil {
		log.Fatal(err)
	}
	groups, err := originalGroups(db, *maxRunes)
	if err != nil {
		log.Fatal(err)
	}
	tg, err := translationGroups(db)
	if err != nil {
		log.Fatal(err)
	}
	groups = append(groups, tg...)
	log.Printf("%s: %d вызовов судьи", *model, len(groups))

	start := time.Now()
	batch := "judge-" + start.UTC().Format("20060102T150405")
	count := map[string]int{}
	var failed, tin, tout int
	for i, g := range groups {
		t0 := time.Now()
		res, err := ol.Chat(*model, g.system, g.user, schema, 16384)
		var v verdicts
		if err == nil {
			if jerr := poc.ParseJSON(res.Content, &v); jerr != nil {
				err = fmt.Errorf("json: %v", jerr)
			}
		}
		poc.LogCall(db, "judge", *model, batch, g.ref, res.In, res.Out, t0, err)
		tin, tout = tin+res.In, tout+res.Out
		if err != nil {
			failed++
			log.Printf("%s: %v", g.ref, err)
			continue
		}
		for _, x := range v.Verdicts {
			if x.N < 1 || x.N > len(g.stmts) {
				continue
			}
			_, err := db.Exec(`UPDATE statements SET judge_model = ?, judge_verdict = ?, judge_reason = ?, removed = ? WHERE id = ?`,
				*model, x.Verdict, x.Reason, x.Verdict == "unsupported", g.stmts[x.N-1].id)
			if err != nil {
				log.Fatal(err)
			}
			count[x.Verdict]++
		}
		if (i+1)%20 == 0 || i+1 == len(groups) {
			el := time.Since(start)
			log.Printf("%d/%d за %s (%.1f с/вызов), решения %v, ошибок %d, токены %d → %d",
				i+1, len(groups), el.Round(time.Second), el.Seconds()/float64(i+1), count, failed, tin, tout)
		}
	}
	log.Printf("готово за %s", time.Since(start).Round(time.Second))
}

// originalGroups — утверждения оригинала без решения, по пересказу и статье.
func originalGroups(db *sql.DB, maxRunes int) ([]group, error) {
	rows, err := db.Query(`
		SELECT st.summary_id, st.article_id, st.id, st.text, s.name, a.title, coalesce(a.text, a.summary, '')
		FROM statements st
		JOIN summaries su ON su.id = st.summary_id AND su.original_id IS NULL
		JOIN articles a ON a.id = st.article_id
		JOIN sources s ON s.id = a.source_id
		WHERE st.judge_verdict IS NULL
		ORDER BY st.summary_id, st.article_id, st.idx`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []group
	var lastSum, lastArt int64
	var source, title, text string
	flush := func() {
		if len(out) == 0 {
			return
		}
		g := &out[len(out)-1]
		var b strings.Builder
		fmt.Fprintf(&b, "Source: %s\nTitle: %s\n\nArticle:\n%s\n\nStatements:\n", source, title, text)
		for k, s := range g.stmts {
			fmt.Fprintf(&b, "%d. %s\n", k+1, s.text)
		}
		g.user = b.String()
	}
	for rows.Next() {
		var sum, art int64
		var s stmt
		var src, ttl, txt string
		if err := rows.Scan(&sum, &art, &s.id, &s.text, &src, &ttl, &txt); err != nil {
			return nil, err
		}
		if sum != lastSum || art != lastArt {
			flush()
			out = append(out, group{ref: fmt.Sprintf("summary %d article %d", sum, art), system: systemOriginal})
			lastSum, lastArt = sum, art
			source, title, text = src, ttl, poc.Truncate(txt, maxRunes)
		}
		out[len(out)-1].stmts = append(out[len(out)-1].stmts, s)
	}
	flush()
	return out, rows.Err()
}

// translationGroups — переведенные утверждения без решения, по пересказу.
func translationGroups(db *sql.DB) ([]group, error) {
	rows, err := db.Query(`
		SELECT su.id, su.lang, st.id, st.text, o.text
		FROM statements st
		JOIN summaries su ON su.id = st.summary_id AND su.original_id IS NOT NULL
		JOIN statements o ON o.summary_id = su.original_id AND o.idx = st.idx
		WHERE st.judge_verdict IS NULL
		ORDER BY su.id, st.idx`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []group
	var last int64
	for rows.Next() {
		var sum int64
		var lang string
		var s stmt
		if err := rows.Scan(&sum, &lang, &s.id, &s.text, &s.orig); err != nil {
			return nil, err
		}
		if sum != last {
			out = append(out, group{ref: fmt.Sprintf("summary %d", sum),
				system: systemTranslation, user: fmt.Sprintf("Target language: %s\n\n", langName[lang])})
			last = sum
		}
		g := &out[len(out)-1]
		g.stmts = append(g.stmts, s)
		g.user += fmt.Sprintf("%d. Original: %s\n   Translation: %s\n", len(g.stmts), s.orig, s.text)
	}
	return out, rows.Err()
}
