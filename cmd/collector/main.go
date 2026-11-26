// collector — сборщик статей для PoC (день 1).
// Раз в час опрашивает активные источники из таблицы sources: RSS/Atom/RDF
// или карту сайта. Для новых статей скачивает страницу, достает основной
// текст (readability), определяет язык и пишет в таблицу articles.
// Ошибки источника пишет в sources.last_error и продолжает работу.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

type source struct {
	ID              int64
	Name, URL, Kind string
}

type stats struct {
	mu                         sync.Mutex
	polled, srcErr, candidates int
	byStatus                   map[string]int
	byLang                     map[string]int
}

func (s *stats) add(f func(*stats)) { s.mu.Lock(); f(s); s.mu.Unlock() }

type collector struct {
	db        *sql.DB
	window    time.Duration
	perSource int
	srcW      int
	artW      int
	gate      *hostGate
}

const timeFmt = time.RFC3339

func ts(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(timeFmt)
}

func (c *collector) sources() ([]source, error) {
	rows, err := c.db.Query(`SELECT id, name, feed_url, kind FROM sources WHERE active = 1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []source
	for rows.Next() {
		var s source
		if err := rows.Scan(&s.ID, &s.Name, &s.URL, &s.Kind); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (c *collector) known(u string) bool {
	var n int
	c.db.QueryRow(`SELECT count(*) FROM articles WHERE url = ?`, u).Scan(&n)
	return n > 0
}

type job struct {
	src source
	it  item
}

// cycle — один проход по всем источникам.
func (c *collector) cycle() {
	start := time.Now()
	since := start.Add(-c.window)
	srcs, err := c.sources()
	if err != nil {
		log.Printf("sources: %v", err)
		return
	}
	st := &stats{byStatus: map[string]int{}, byLang: map[string]int{}}
	jobs := make(chan job)
	seen := sync.Map{}

	var artWG sync.WaitGroup
	for w := 0; w < c.artW; w++ {
		artWG.Add(1)
		go func() {
			defer artWG.Done()
			for j := range jobs {
				c.store(j, st)
			}
		}()
	}

	srcCh := make(chan source)
	var srcWG sync.WaitGroup
	for w := 0; w < c.srcW; w++ {
		srcWG.Add(1)
		go func() {
			defer srcWG.Done()
			for s := range srcCh {
				items, err := c.poll(s, since)
				c.markSource(s, err)
				st.add(func(st *stats) {
					st.polled++
					if err != nil {
						st.srcErr++
					}
				})
				if err != nil {
					continue
				}
				n := 0
				for _, it := range items {
					if n == c.perSource {
						break
					}
					if !it.Published.IsZero() && it.Published.Before(since) {
						continue
					}
					if _, dup := seen.LoadOrStore(it.URL, true); dup || c.known(it.URL) {
						continue
					}
					n++
					st.add(func(st *stats) { st.candidates++ })
					jobs <- job{s, it}
				}
			}
		}()
	}
	for _, s := range srcs {
		srcCh <- s
	}
	close(srcCh)
	srcWG.Wait()
	close(jobs)
	artWG.Wait()

	log.Printf("cycle done in %s: sources %d (errors %d), new articles %d, by status %v, by lang %v",
		time.Since(start).Round(time.Second), st.polled, st.srcErr, st.candidates, st.byStatus, st.byLang)
}

func (c *collector) poll(s source, since time.Time) ([]item, error) {
	var items []item
	var err error
	c.gate.do(s.URL, func() {
		if s.Kind == "sitemap" {
			items, err = sitemapItems(s.URL, since, 0)
			return
		}
		var body []byte
		var final string
		body, final, err = fetch(s.URL, acceptXML)
		if err == nil {
			items, err = parseFeed(body, final)
		}
	})
	return items, err
}

func (c *collector) markSource(s source, err error) {
	now := ts(time.Now())
	if err != nil {
		c.db.Exec(`UPDATE sources SET last_polled = ?, last_error = ? WHERE id = ?`, now, err.Error(), s.ID)
		log.Printf("source %d %q: %v", s.ID, s.Name, err)
		return
	}
	c.db.Exec(`UPDATE sources SET last_polled = ?, last_ok = ?, last_error = NULL WHERE id = ?`, now, now, s.ID)
}

func (c *collector) store(j job, st *stats) {
	var a article
	var err error
	c.gate.do(j.it.URL, func() { a, err = extract(j.it) })
	if err != nil {
		log.Printf("article %s: %v", j.it.URL, err)
	}
	if a.Title == "" {
		a.Title = a.URL
	}
	a.Lang = detectLang(a.Title, a.Text)
	if a.Text != "" {
		a.Hash = contentHash(a.Text)
	}
	_, err = c.db.Exec(`INSERT INTO articles (source_id, url, title, summary, published_at, fetched_at, lang, text, text_status, content_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(url) DO NOTHING`,
		j.src.ID, a.URL, a.Title, nullable(a.Summary), ts(a.Published), ts(time.Now()), nullable(a.Lang), nullable(a.Text), a.Status, nullable(a.Hash))
	if err != nil {
		log.Printf("insert %s: %v", a.URL, err)
		return
	}
	st.add(func(st *stats) { st.byStatus[a.Status]++; st.byLang[a.Lang]++ })
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func main() {
	dbPath := flag.String("db", "data/poc.db", "база SQLite")
	interval := flag.Duration("interval", time.Hour, "период опроса")
	window := flag.Duration("window", 36*time.Hour, "берем статьи не старше")
	perSource := flag.Int("per-source", 100, "не больше новых статей с источника за проход")
	once := flag.Bool("once", false, "один проход и выход")
	flag.Parse()

	db, err := sql.Open("sqlite", "file:"+*dbPath+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		log.Fatal(err)
	}
	// Один писатель: SQLite не любит параллельные записи.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		log.Fatal(err)
	}
	c := &collector{db: db, window: *window, perSource: *perSource, srcW: 16, artW: 16,
		gate: &hostGate{hosts: map[string]*sync.Mutex{}}}

	log.Printf("collector start: interval %s, window %s", *interval, *window)
	c.cycle()
	if *once {
		return
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	t := time.NewTicker(*interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			c.cycle()
		case s := <-stop:
			fmt.Println("stop:", s)
			return
		}
	}
}
