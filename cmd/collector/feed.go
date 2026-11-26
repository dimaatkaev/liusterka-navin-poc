package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

// item — кандидат в статьи из ленты или карты сайта.
type item struct {
	URL, Title, Summary string
	Published           time.Time // нулевое, если дата неизвестна
}

type feedDoc struct {
	XMLName xml.Name
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	Items   []rssItem `xml:"item"` // RDF: item на верхнем уровне
	Entries []struct {
		Title string `xml:"title"`
		Links []struct {
			Href string `xml:"href,attr"`
			Rel  string `xml:"rel,attr"`
		} `xml:"link"`
		Summary   string `xml:"summary"`
		Content   string `xml:"content"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
	} `xml:"entry"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
	DCDate      string `xml:"date"`
}

var dateLayouts = []string{
	time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, time.RFC3339, time.RFC3339Nano,
	"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "Mon, 02 Jan 2006 15:04:05 Z",
	"2 Jan 2006 15:04:05 -0700", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "Mon, 2 Jan 2006 15:04 -0700",
	"2006-01-02T15:04-07:00", "2006-01-02",
}

func parseDate(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func newDecoder(body []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	// Ленты бывают в windows-1251 и подобных кодировках.
	dec.CharsetReader = charset.NewReaderLabel
	return dec
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

// plain убирает HTML-теги из анонса.
func plain(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(htmlUnescape(s)), " ")
}

var htmlUnescape = strings.NewReplacer("&nbsp;", " ", "&amp;", "&", "&quot;", `"`, "&#39;", "'", "&lt;", "<", "&gt;", ">").Replace

func parseFeed(body []byte, base string) ([]item, error) {
	var d feedDoc
	if err := newDecoder(body).Decode(&d); err != nil {
		return nil, fmt.Errorf("not a feed: %v", err)
	}
	var out []item
	switch strings.ToLower(d.XMLName.Local) {
	case "rss", "rdf":
		items := d.Channel.Items
		if len(items) == 0 {
			items = d.Items
		}
		for _, it := range items {
			link := strings.TrimSpace(it.Link)
			if link == "" && strings.HasPrefix(it.GUID, "http") {
				link = strings.TrimSpace(it.GUID)
			}
			pub := parseDate(it.PubDate)
			if pub.IsZero() {
				pub = parseDate(it.DCDate)
			}
			out = append(out, item{URL: link, Title: plain(it.Title), Summary: plain(it.Description), Published: pub})
		}
	case "feed":
		for _, e := range d.Entries {
			var link string
			for _, l := range e.Links {
				if l.Rel == "" || l.Rel == "alternate" {
					link = l.Href
					break
				}
			}
			pub := parseDate(e.Published)
			if pub.IsZero() {
				pub = parseDate(e.Updated)
			}
			sum := e.Summary
			if sum == "" {
				sum = e.Content
			}
			out = append(out, item{URL: strings.TrimSpace(link), Title: plain(e.Title), Summary: plain(sum), Published: pub})
		}
	default:
		return nil, fmt.Errorf("not a feed: <%s>", d.XMLName.Local)
	}
	return resolve(out, base), nil
}

func resolve(items []item, base string) []item {
	b, _ := url.Parse(base)
	var out []item
	for _, it := range items {
		u, err := url.Parse(it.URL)
		if it.URL == "" || err != nil {
			continue
		}
		if b != nil {
			u = b.ResolveReference(u)
		}
		u.Fragment = ""
		it.URL = u.String()
		out = append(out, it)
	}
	return out
}

type sitemapDoc struct {
	XMLName  xml.Name
	Sitemaps []struct {
		Loc     string `xml:"loc"`
		Lastmod string `xml:"lastmod"`
	} `xml:"sitemap"`
	URLs []struct {
		Loc       string `xml:"loc"`
		Lastmod   string `xml:"lastmod"`
		NewsTitle string `xml:"news>title"`
		NewsDate  string `xml:"news>publication_date"`
	} `xml:"url"`
}

// Вложенные карты, в которых нет статей.
var skipSitemapRe = regexp.MustCompile(`(?i)(tag|category|author|page|root)[^/]*\.xml`)

// Первый сегмент пути из двух букв — языковая версия той же статьи
// (nashaniva.com/ru/123): берем только основную.
var langPrefixRe = regexp.MustCompile(`^/[a-z]{2}(/|$)`)

// sitemapItems обходит карту сайта и возвращает страницы, измененные после since.
// Из индекса берет до трех самых свежих вложенных карт.
func sitemapItems(u string, since time.Time, depth int) ([]item, error) {
	body, final, err := fetch(u, acceptXML)
	if err != nil {
		return nil, err
	}
	var d sitemapDoc
	if err := newDecoder(body).Decode(&d); err != nil {
		return nil, fmt.Errorf("not a sitemap: %v", err)
	}
	if len(d.Sitemaps) > 0 {
		if depth > 1 {
			return nil, fmt.Errorf("sitemap index too deep")
		}
		type child struct {
			loc string
			mod time.Time
		}
		var cs []child
		for _, s := range d.Sitemaps {
			mod := parseDate(s.Lastmod)
			if skipSitemapRe.MatchString(s.Loc) || (!mod.IsZero() && mod.Before(since)) {
				continue
			}
			cs = append(cs, child{strings.TrimSpace(s.Loc), mod})
		}
		sort.Slice(cs, func(i, j int) bool { return cs[i].mod.After(cs[j].mod) })
		var out []item
		for i, c := range cs {
			if i == 3 {
				break
			}
			its, err := sitemapItems(c.loc, since, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, its...)
		}
		return out, nil
	}
	var out []item
	for _, x := range d.URLs {
		pub := parseDate(x.NewsDate)
		if pub.IsZero() {
			pub = parseDate(x.Lastmod)
		}
		if pub.IsZero() || pub.Before(since) {
			continue
		}
		p, err := url.Parse(strings.TrimSpace(x.Loc))
		if err != nil || strings.Trim(p.Path, "/") == "" || langPrefixRe.MatchString(p.Path) {
			continue
		}
		out = append(out, item{URL: p.String(), Title: x.NewsTitle, Published: pub})
	}
	return resolve(out, final), nil
}

func readAllLimited(r io.Reader) ([]byte, error) { return io.ReadAll(io.LimitReader(r, 10<<20)) }
