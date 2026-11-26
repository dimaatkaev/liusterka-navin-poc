package poc

import (
	"database/sql"
	"time"
)

// Article — то, что нужно для пар и историй: без полного текста.
type Article struct {
	ID       int64
	SourceID int64
	Source   string
	Title    string
	Lead     string
	Lang     string
	Hash     string
	Time     time.Time
}

// LoadArticles читает статьи по времени публикации. Если даты нет или она
// позже сбора (часовые пояса в лентах), берем время сбора.
func LoadArticles(db *sql.DB, leadRunes int) ([]Article, error) {
	rows, err := db.Query(`SELECT a.id, a.source_id, s.name, a.title, coalesce(a.text, a.summary, ''),
		coalesce(a.lang, ''), coalesce(a.content_hash, ''), coalesce(a.published_at, ''), a.fetched_at
		FROM articles a JOIN sources s ON s.id = a.source_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Article
	for rows.Next() {
		var a Article
		var text, pub, fetched string
		if err := rows.Scan(&a.ID, &a.SourceID, &a.Source, &a.Title, &text, &a.Lang, &a.Hash, &pub, &fetched); err != nil {
			return nil, err
		}
		a.Lead = Lead("", text, leadRunes)
		f, _ := time.Parse(TimeFmt, fetched)
		a.Time = f
		if p, err := time.Parse(TimeFmt, pub); err == nil && p.Before(f.Add(time.Hour)) {
			a.Time = p
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
