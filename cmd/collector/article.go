package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"codeberg.org/readeck/go-readability/v2"
	"github.com/pemistahl/lingua-go"
	"golang.org/x/net/html/charset"
)

const userAgent = "Mozilla/5.0 (compatible; LiusterkaPoC/0.1; +https://liusterka-navin.org)"

const (
	acceptXML  = "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.5"
	acceptHTML = "text/html, application/xhtml+xml;q=0.9, */*;q=0.5"
)

// Статья короче — скорее всего анонс или платный доступ.
const minFullRunes = 800

// Адреса статей приходят из чужих лент, поэтому ходим только на публичные IP:
// проверка при соединении закрывает и редиректы, и подмену DNS.
var client = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		Proxy:       http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}).DialContext,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return checkScheme(req.URL)
	},
}

func publicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return fmt.Errorf("non-public address %s", ip)
	}
	return nil
}

func checkScheme(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q not allowed", u.Scheme)
	}
	return nil
}

// fetch возвращает тело как есть: кодировку XML разбирает декодер по объявлению в документе.
func fetch(u, accept string) ([]byte, string, error) {
	body, final, _, err := get(u, accept)
	return body, final, err
}

// fetchHTML переводит страницу в UTF-8 по заголовку Content-Type и <meta charset>.
func fetchHTML(u string) ([]byte, string, error) {
	body, final, ctype, err := get(u, acceptHTML)
	if err != nil {
		return nil, "", err
	}
	r, err := charset.NewReader(bytes.NewReader(body), ctype)
	if err != nil {
		return nil, "", err
	}
	body, err = readAllLimited(r)
	return body, final, err
}

func get(u, accept string) ([]byte, string, string, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, "", "", err
	}
	if err := checkScheme(req.URL); err != nil {
		return nil, "", "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", accept)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := readAllLimited(resp.Body)
	return body, resp.Request.URL.String(), resp.Header.Get("Content-Type"), err
}

// hostGate пропускает к одному сайту не больше одного запроса в секунду.
type hostGate struct {
	mu    sync.Mutex
	hosts map[string]*sync.Mutex
}

func (g *hostGate) do(u string, f func()) {
	h := u
	if p, err := url.Parse(u); err == nil {
		h = p.Host
	}
	g.mu.Lock()
	m := g.hosts[h]
	if m == nil {
		m = &sync.Mutex{}
		g.hosts[h] = m
	}
	g.mu.Unlock()
	m.Lock()
	defer func() { time.Sleep(time.Second); m.Unlock() }()
	f()
}

type article struct {
	item
	Text, Status, Lang, Hash string
}

// extract скачивает страницу и достает основной текст.
// Если страница не скачалась, оставляет анонс из ленты со статусом failed.
func extract(it item) (article, error) {
	a := article{item: it, Text: it.Summary, Status: "failed"}
	body, final, err := fetchHTML(it.URL)
	if err != nil {
		return a, err
	}
	pu, _ := url.Parse(final)
	ra, err := readability.FromReader(bytes.NewReader(body), pu)
	if err != nil {
		return a, err
	}
	var sb strings.Builder
	if ra.Node != nil {
		if err := ra.RenderText(&sb); err != nil {
			return a, err
		}
	}
	text := normalize(sb.String())
	if a.Title == "" {
		a.Title = ra.Title()
	}
	if a.Published.IsZero() {
		if t, err := ra.PublishedTime(); err == nil {
			a.Published = t
		}
	}
	if utf8.RuneCountInString(text) >= minFullRunes {
		a.Text, a.Status = text, "full"
	} else {
		a.Status = "teaser"
		if utf8.RuneCountInString(text) > utf8.RuneCountInString(a.Text) {
			a.Text = text
		}
	}
	return a, nil
}

// normalize схлопывает пробелы внутри строк и пустые строки между абзацами.
func normalize(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func contentHash(text string) string {
	s := strings.ToLower(strings.Join(strings.Fields(text), " "))
	if len(s) > 4000 {
		s = s[:4000]
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// Языки источников PoC. Чем короче список, тем точнее различаются
// близкие языки: белорусский, русский и украинский.
var detector = lingua.NewLanguageDetectorBuilder().FromLanguages(
	lingua.English, lingua.Belarusian, lingua.Russian, lingua.Ukrainian, lingua.Polish,
	lingua.Lithuanian, lingua.Latvian, lingua.Estonian, lingua.German, lingua.French,
	lingua.Spanish, lingua.Italian, lingua.Portuguese, lingua.Dutch, lingua.Swedish,
	lingua.Finnish, lingua.Danish, lingua.Czech, lingua.Slovak, lingua.Romanian, lingua.Hungarian,
).WithPreloadedLanguageModels().Build()

func detectLang(title, text string) string {
	s := title + "\n" + text
	if r := []rune(s); len(r) > 1500 {
		s = string(r[:1500])
	}
	if l, ok := detector.DetectLanguageOf(s); ok {
		return strings.ToLower(l.IsoCode639_1().String())
	}
	return ""
}
