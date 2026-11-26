// feedcheck проверяет доступность RSS/Atom-лент для PoC (день 0).
// Читает CSV (name,group,site,feed) и OPML-каталоги, для каждой ленты
// скачивает ее, считает статьи и дату последней публикации. Если лента
// не указана или не отвечает, ищет ее на главной странице сайта
// (<link rel="alternate" type="application/rss+xml">).
package main

import (
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const userAgent = "Mozilla/5.0 (compatible; LiusterkaPoC/0.1; +https://liusterka-navin.org)"

type source struct {
	Set, Name, Group, Site, Feed string
}

type result struct {
	source
	Status  string // ok, stale, empty, no_feed, error
	FeedURL string
	Format  string
	Items   int
	LastPub time.Time
	Lang    string
	PerDay  float64
	Err     string
}

// Минимальные структуры RSS 2.0, RSS 1.0 (RDF) и Atom.
type rssDoc struct {
	XMLName xml.Name
	Channel struct {
		Language string    `xml:"language"`
		Items    []rssItem `xml:"item"`
	} `xml:"channel"`
	Items   []rssItem `xml:"item"` // RDF: item на верхнем уровне
	Entries []struct {
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
	} `xml:"entry"`
	Lang string `xml:"lang,attr"`
}

type rssItem struct {
	PubDate string `xml:"pubDate"`
	DCDate  string `xml:"date"`
}

var dateLayouts = []string{
	time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, time.RFC3339, time.RFC3339Nano,
	"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "Mon, 02 Jan 2006 15:04:05 Z",
	"2 Jan 2006 15:04:05 -0700", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "Mon, 2 Jan 2006 15:04 -0700",
}

func parseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

var client = &http.Client{Timeout: 20 * time.Second}

func fetch(u string) ([]byte, string, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml, text/html;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, resp.Request.URL.String(), nil
}

// parseFeed возвращает формат, число статей, дату последней и даты всех статей.
func parseFeed(body []byte) (format string, dates []time.Time, items int, lang string, err error) {
	var d rssDoc
	// Для подсчета статей кодировка не важна: битые байты заменяем.
	body = bytes.ToValidUTF8(body, []byte("?"))
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err = dec.Decode(&d); err != nil {
		return "", nil, 0, "", fmt.Errorf("not a feed: %v", err)
	}
	switch strings.ToLower(d.XMLName.Local) {
	case "rss":
		format, lang = "rss", d.Channel.Language
		for _, it := range d.Channel.Items {
			if t, ok := parseDate(it.PubDate); ok {
				dates = append(dates, t)
			} else if t, ok := parseDate(it.DCDate); ok {
				dates = append(dates, t)
			}
		}
		items = len(d.Channel.Items)
	case "rdf":
		format, lang = "rdf", d.Channel.Language
		for _, it := range d.Items {
			if t, ok := parseDate(it.DCDate); ok {
				dates = append(dates, t)
			}
		}
		items = len(d.Items)
	case "feed":
		format, lang = "atom", d.Lang
		for _, e := range d.Entries {
			if t, ok := parseDate(e.Published); ok {
				dates = append(dates, t)
			} else if t, ok := parseDate(e.Updated); ok {
				dates = append(dates, t)
			}
		}
		items = len(d.Entries)
	default:
		return "", nil, 0, "", fmt.Errorf("not a feed: <%s>", d.XMLName.Local)
	}
	return format, dates, items, lang, nil
}

var commonPaths = []string{"/feed", "/feed/", "/rss", "/rss.xml", "/rss/", "/feed.xml", "/index.xml", "/atom.xml", "/feeds/posts/default"}

var altRe = regexp.MustCompile(`(?i)<link[^>]+type=["']application/(rss|atom)\+xml["'][^>]*>`)
var hrefRe = regexp.MustCompile(`(?i)href=["']([^"']+)["']`)

func discover(site string) (string, error) {
	body, final, err := fetch(site)
	if err != nil {
		return "", err
	}
	m := altRe.Find(body)
	if m == nil {
		return "", fmt.Errorf("no <link rel=alternate> on %s", site)
	}
	h := hrefRe.FindSubmatch(m)
	if h == nil {
		return "", fmt.Errorf("alternate link without href")
	}
	base, _ := url.Parse(final)
	ref, err := url.Parse(strings.TrimSpace(string(h[1])))
	if err != nil {
		return "", err
	}
	return base.ResolveReference(ref).String(), nil
}

func check(s source, now time.Time, staleDays int) result {
	r := result{source: s}
	try := func(u string) error {
		body, final, err := fetch(u)
		if err != nil {
			return err
		}
		f, dates, n, lang, err := parseFeed(body)
		if err != nil {
			return err
		}
		r.FeedURL, r.Format, r.Items, r.Lang = final, f, n, lang
		sort.Slice(dates, func(i, j int) bool { return dates[i].After(dates[j]) })
		if len(dates) > 0 {
			r.LastPub = dates[0]
			// Статей в сутки: число датированных статей / их разброс во времени.
			if span := dates[0].Sub(dates[len(dates)-1]).Hours() / 24; len(dates) > 1 && span > 0.04 {
				r.PerDay = float64(len(dates)-1) / span
			}
		}
		return nil
	}
	var err error
	if s.Feed != "" {
		err = try(s.Feed)
	}
	if s.Feed == "" || err != nil {
		if s.Site == "" {
			r.Status, r.Err = "error", errStr(err)
			return r
		}
		alt, derr := discover(s.Site)
		if derr == nil {
			err = try(alt)
		}
		if derr != nil || err != nil {
			// Многие сайты не объявляют ленту: пробуем типичные адреса.
			ok := false
			for _, p := range commonPaths {
				if try(strings.TrimRight(s.Site, "/")+p) == nil {
					ok = true
					break
				}
			}
			if !ok {
				r.Status, r.Err = "no_feed", strings.Trim(errStr(err)+"; "+errStr(derr), "; ")
				return r
			}
		}
	}
	switch {
	case r.Items == 0:
		r.Status = "empty"
	case r.LastPub.IsZero():
		r.Status = "ok" // дат нет, но статьи есть: проверим при сборе
	case now.Sub(r.LastPub) > time.Duration(staleDays)*24*time.Hour:
		r.Status = "stale"
	default:
		r.Status = "ok"
	}
	return r
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func readCSV(path, set string) ([]source, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	var out []source
	for _, r := range rows[1:] {
		out = append(out, source{Set: set, Name: r[0], Group: r[1], Site: r[2], Feed: r[3]})
	}
	return out, nil
}

type opml struct {
	Outlines []struct {
		Text    string `xml:"text,attr"`
		XMLURL  string `xml:"xmlUrl,attr"`
		HTMLURL string `xml:"htmlUrl,attr"`
	} `xml:"body>outline"`
}

func readOPML(path string) ([]source, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var o opml
	// Каталоги содержат неэкранированные & в URL, поэтому разбираем нестрого.
	dec := xml.NewDecoder(bytes.NewReader(b))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	if err := dec.Decode(&o); err != nil {
		return nil, err
	}
	group := strings.TrimSuffix(filepath.Base(path), ".opml")
	var out []source
	for _, ol := range o.Outlines {
		if ol.XMLURL != "" {
			out = append(out, source{Set: "catalog", Name: ol.Text, Group: group, Site: ol.HTMLURL, Feed: ol.XMLURL})
		}
	}
	return out, nil
}

func main() {
	product := flag.String("product", "feeds/product.csv", "ленты текущей версии")
	extra := flag.String("extra", "feeds/extra.csv", "дополнительные европейские издания")
	opmlDir := flag.String("opml", "feeds/opml", "каталог OPML")
	out := flag.String("out", "feeds/checked.csv", "результат")
	staleDays := flag.Int("stale", 30, "лента без публикаций дольше N дней считается мертвой")
	workers := flag.Int("workers", 20, "параллельных запросов")
	flag.Parse()

	var all []source
	for _, p := range []struct{ path, set string }{{*product, "product"}, {*extra, "extra"}} {
		s, err := readCSV(p.path, p.set)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		all = append(all, s...)
	}
	files, _ := filepath.Glob(filepath.Join(*opmlDir, "*.opml"))
	seen := map[string]bool{}
	for _, s := range all {
		seen[strings.ToLower(s.Feed)] = true
	}
	for _, f := range files {
		s, err := readOPML(f)
		if err != nil {
			fmt.Fprintln(os.Stderr, f, err)
			continue
		}
		for _, x := range s {
			if k := strings.ToLower(x.Feed); !seen[k] {
				seen[k] = true
				all = append(all, x)
			}
		}
	}

	now := time.Now()
	results := make([]result, len(all))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i] = check(all[i], now, *staleDays)
			}
		}()
	}
	for i := range all {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	f, err := os.Create(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"set", "name", "group", "site", "status", "feed_url", "format", "items", "per_day", "last_pub", "lang", "error"})
	counts := map[string]map[string]int{}
	perDay := map[string]float64{}
	for _, r := range results {
		last := ""
		if !r.LastPub.IsZero() {
			last = r.LastPub.UTC().Format("2006-01-02 15:04")
		}
		w.Write([]string{r.Set, r.Name, r.Group, r.Site, r.Status, r.FeedURL, r.Format, strconv.Itoa(r.Items),
			strconv.FormatFloat(r.PerDay, 'f', 1, 64), last, r.Lang, r.Err})
		if counts[r.Set] == nil {
			counts[r.Set] = map[string]int{}
		}
		counts[r.Set][r.Status]++
		if r.Status == "ok" {
			perDay[r.Set] += r.PerDay
		}
	}
	w.Flush()
	for _, set := range []string{"product", "extra", "catalog"} {
		fmt.Printf("%-8s %v  статей/сутки (живые ленты): ~%.0f\n", set, counts[set], perDay[set])
	}
}
