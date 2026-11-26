// ollamameter — прокси перед Ollama, который считает токены по моделям.
// Сама Ollama не хранит статистику: в ее логе нет ни модели, ни токенов.
// Клиенты (команды PoC) ходят на :11433 вместо :11434,
// прокси передает запрос в Ollama как есть и из ответа берет модель и токены:
//
//	/api/generate, /api/chat    prompt_eval_count, eval_count, eval_duration (в потоке — из строки done:true)
//	/api/embed                  prompt_eval_count
//	/v1/chat/completions и др.  usage.prompt_tokens, usage.completion_tokens
//
// Для потоковых запросов /v1 прокси добавляет stream_options.include_usage,
// иначе OpenAI-совместимый ответ не содержит токенов.
// Каждый запрос — строка в таблице usage базы SQLite.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS usage (
    id            INTEGER PRIMARY KEY,
    ts            TEXT NOT NULL,      -- начало запроса, UTC
    client        TEXT,               -- User-Agent
    path          TEXT NOT NULL,
    model         TEXT,
    status        INTEGER,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    eval_ms       INTEGER,            -- время генерации по данным Ollama, только /api
    total_ms      INTEGER NOT NULL    -- время запроса целиком
);
CREATE INDEX IF NOT EXISTS usage_ts ON usage(ts);`

// Пути, где есть токены. Остальные (/api/ps, /api/tags…) просто проксируем.
var metered = map[string]bool{
	"/api/generate": true, "/api/chat": true, "/api/embed": true, "/api/embeddings": true,
	"/v1/chat/completions": true, "/v1/completions": true, "/v1/embeddings": true, "/v1/responses": true,
}

type record struct {
	ts             time.Time
	client, path   string
	model          string
	status         int
	prompt, output int
	evalMs         int64
	hasEval        bool
}

// counts — поля ответа Ollama и OpenAI, из которых берем токены.
type counts struct {
	Model           string `json:"model"`
	Done            bool   `json:"done"`
	PromptEvalCount int    `json:"prompt_eval_count"`
	EvalCount       int    `json:"eval_count"`
	EvalDuration    int64  `json:"eval_duration"`
	Usage           *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		InputTokens      int `json:"input_tokens"`
		OutputTokens     int `json:"output_tokens"`
	} `json:"usage"`
	// /v1/responses в потоке: usage внутри объекта response.
	// В /api/generate response — строка с текстом, поэтому разбираем отдельно.
	Response json.RawMessage `json:"response"`
}

// Имя модели из запроса или ответа сохраняем, только если оно похоже на тег Ollama.
var modelRe = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,128}$`)

func (r *record) take(line []byte) {
	line = bytes.TrimSpace(line)
	line = bytes.TrimPrefix(line, []byte("data:"))
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var c counts
	if json.Unmarshal(line, &c) != nil {
		return
	}
	if r.model == "" && modelRe.MatchString(c.Model) {
		r.model = c.Model
	}
	switch {
	case c.Usage != nil:
		r.prompt = max(c.Usage.PromptTokens, c.Usage.InputTokens)
		r.output = max(c.Usage.CompletionTokens, c.Usage.OutputTokens)
	case len(c.Response) > 0 && c.Response[0] == '{':
		var resp struct {
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(c.Response, &resp) == nil && resp.Usage != nil {
			r.prompt, r.output = resp.Usage.InputTokens, resp.Usage.OutputTokens
		}
	case c.PromptEvalCount > 0 || c.EvalCount > 0:
		// В потоке /api счетчики приходят только в последней строке.
		r.prompt, r.output = c.PromptEvalCount, c.EvalCount
		if c.EvalDuration > 0 {
			r.evalMs, r.hasEval = c.EvalDuration/1e6, true
		}
	}
}

// meterBody пропускает ответ клиенту без задержки и параллельно разбирает его по строкам.
type meterBody struct {
	io.ReadCloser
	rec  *record
	buf  []byte
	once sync.Once
	done func(*record)
}

func (m *meterBody) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	if n > 0 {
		m.buf = append(m.buf, p[:n]...)
		for {
			i := bytes.IndexByte(m.buf, '\n')
			if i < 0 {
				break
			}
			m.rec.take(m.buf[:i])
			m.buf = m.buf[i+1:]
		}
	}
	if err == io.EOF {
		m.finish()
	}
	return n, err
}

func (m *meterBody) Close() error {
	m.finish()
	return m.ReadCloser.Close()
}

func (m *meterBody) finish() {
	m.once.Do(func() {
		m.rec.take(m.buf) // ответ без перевода строки в конце
		m.buf = nil
		m.done(m.rec)
	})
}

type ctxKey struct{}

func main() {
	listen := flag.String("listen", "127.0.0.1:11433", "адрес прокси")
	upstream := flag.String("upstream", "http://127.0.0.1:11434", "адрес Ollama")
	dbPath := flag.String("db", "data/ollama-usage.db", "база статистики")
	flag.Parse()

	db, err := sql.Open("sqlite", "file:"+*dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		log.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		log.Fatal(err)
	}
	save := func(r *record) {
		var evalMs any
		if r.hasEval {
			evalMs = r.evalMs
		}
		_, err := db.Exec(`INSERT INTO usage (ts, client, path, model, status, prompt_tokens, output_tokens, eval_ms, total_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.ts.UTC().Format(time.RFC3339), r.client, r.path, r.model, r.status,
			r.prompt, r.output, evalMs, time.Since(r.ts).Milliseconds())
		if err != nil {
			log.Printf("save: %v", err)
		}
	}

	target, err := url.Parse(*upstream)
	if err != nil {
		log.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1 // потоковые ответы отдаем сразу
	proxy.ModifyResponse = func(resp *http.Response) error {
		rec, ok := resp.Request.Context().Value(ctxKey{}).(*record)
		if !ok {
			return nil
		}
		rec.status = resp.StatusCode
		resp.Body = &meterBody{ReadCloser: resp.Body, rec: rec, done: save}
		return nil
	}

	http.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || !metered[req.URL.Path] {
			proxy.ServeHTTP(w, req)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ua := req.UserAgent()
		if len(ua) > 200 {
			ua = ua[:200]
		}
		rec := &record{ts: time.Now(), client: ua, path: req.URL.Path}
		var in map[string]any
		if json.Unmarshal(body, &in) == nil {
			if m, _ := in["model"].(string); modelRe.MatchString(m) {
				rec.model = m
			}
			if stream, _ := in["stream"].(bool); stream && strings.HasPrefix(req.URL.Path, "/v1/") && req.URL.Path != "/v1/responses" {
				opts, _ := in["stream_options"].(map[string]any)
				if opts == nil {
					opts = map[string]any{}
				}
				if _, set := opts["include_usage"]; !set {
					opts["include_usage"] = true
					in["stream_options"] = opts
					if b, err := json.Marshal(in); err == nil {
						body = b
					}
				}
			}
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, rec))
		proxy.ServeHTTP(w, req)
	})

	log.Printf("ollamameter %s -> %s, db %s", *listen, *upstream, *dbPath)
	log.Fatal(http.ListenAndServe(*listen, nil))
}
