// Package poc — общее для команд дня 2 и дальше: база, .env, клиент Ollama,
// журнал вызовов моделей и работа с векторами.
package poc

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const TimeFmt = time.RFC3339

// LoadEnv читает .env и задает переменные, которых еще нет в окружении.
// Значения не печатаем.
func LoadEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if i := strings.Index(v, " #"); i >= 0 {
			v = v[:i]
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}

func Env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func OpenDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// Один писатель: сборщик пишет в ту же базу.
	db.SetMaxOpenConns(1)
	return db, db.Ping()
}

// Векторы храним как float32 little-endian.

func EncodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

func DecodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func Normalize(v []float32) {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return
	}
	n := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= n
	}
}

// Dot для нормированных векторов — косинусное сходство.
func Dot(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

// LoadVecs читает нормированные векторы всех статей для модели.
func LoadVecs(db *sql.DB, model string) (map[int64][]float32, error) {
	rows, err := db.Query(`SELECT article_id, vec FROM embeddings WHERE model = ?`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]float32{}
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		v := DecodeVec(b)
		Normalize(v)
		out[id] = v
	}
	return out, rows.Err()
}

// Ollama — клиент API Ollama. По умолчанию ходим через ollamameter (:11433).
type Ollama struct {
	URL  string
	HTTP *http.Client
}

func NewOllama() *Ollama {
	return &Ollama{URL: strings.TrimRight(Env("OLLAMA_URL", "http://localhost:11433"), "/"),
		HTTP: &http.Client{Timeout: 15 * time.Minute}}
}

func (o *Ollama) post(path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", o.URL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "liusterka-poc/"+path)
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d: %.300s", path, resp.StatusCode, b)
	}
	return json.Unmarshal(b, out)
}

// Embed возвращает векторы и число входных токенов.
func (o *Ollama) Embed(model string, input []string) ([][]float32, int, error) {
	var r struct {
		Embeddings      [][]float32 `json:"embeddings"`
		PromptEvalCount int         `json:"prompt_eval_count"`
	}
	err := o.post("/api/embed", map[string]any{"model": model, "input": input, "truncate": true}, &r)
	if err == nil && len(r.Embeddings) != len(input) {
		err = fmt.Errorf("embed: %d vectors for %d inputs", len(r.Embeddings), len(input))
	}
	return r.Embeddings, r.PromptEvalCount, err
}

type ChatResult struct {
	Content      string
	In, Out      int
	EvalDuration time.Duration
}

// Chat — один запрос без потока. schema — JSON-схема ответа (format Ollama),
// рассуждения модели выключены: нужен только JSON.
func (o *Ollama) Chat(model, system, user string, schema any, numCtx int) (ChatResult, error) {
	var r struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		PromptEvalCount int   `json:"prompt_eval_count"`
		EvalCount       int   `json:"eval_count"`
		EvalDuration    int64 `json:"eval_duration"`
	}
	req := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"stream":  false,
		"think":   false,
		"options": map[string]any{"temperature": 0, "num_ctx": numCtx},
	}
	if schema != nil {
		req["format"] = schema
	}
	err := o.post("/api/chat", req, &r)
	return ChatResult{r.Message.Content, r.PromptEvalCount, r.EvalCount, time.Duration(r.EvalDuration)}, err
}

// LogCall пишет вызов модели в llm_calls. Модели локальные, cost_usd = 0:
// стоимость считаем в день 5 по токенам.
func LogCall(db *sql.DB, stage, model, batch, ref string, in, out int, start time.Time, callErr error) {
	var e any
	if callErr != nil {
		e = callErr.Error()
	}
	_, err := db.Exec(`INSERT INTO llm_calls (stage, model, batch_id, ref_id, input_tokens, output_tokens, submitted_at, finished_at, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, stage, model, batch, ref, in, out,
		start.UTC().Format(TimeFmt), time.Now().UTC().Format(TimeFmt), e)
	if err != nil {
		fmt.Fprintln(os.Stderr, "llm_calls:", err)
	}
}

// Lead — заголовок и начало текста: по ним строим вектор статьи.
func Lead(title, text string, runes int) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > runes {
		text = string(r[:runes])
	}
	return strings.TrimSpace(title + "\n" + text)
}

// ErrNoStructured — Ollama не умеет ограничивать ответ схемой для этой модели:
// у моделей на движке MLX в сборке brew нет библиотеки xgrammar.
func ErrNoStructured(err error) bool {
	return err != nil && strings.Contains(err.Error(), "structured output is unavailable")
}

// ParseJSON достает JSON-объект из ответа модели без ограничения схемой:
// модель может обернуть его в ```json или добавить текст вокруг. Движок MLX
// в Ollama иногда теряет последний токен, обычно закрывающую «}», поэтому
// незакрытые скобки дописываем.
func ParseJSON(content string, v any) error {
	i := strings.Index(content, "{")
	if i < 0 {
		return fmt.Errorf("нет JSON в ответе: %.200q", content)
	}
	s := content[i:]
	if j := strings.LastIndex(s, "}"); j >= 0 && json.Unmarshal([]byte(s[:j+1]), v) == nil {
		return nil
	}
	return json.Unmarshal([]byte(closeJSON(s)), v)
}

// closeJSON дописывает закрывающие скобки к оборванному JSON.
func closeJSON(s string) string {
	var stack []byte
	inStr, esc := false, false
	for k := 0; k < len(s); k++ {
		c := s[k]
		switch {
		case esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case c == '"':
			inStr = !inStr
		case inStr:
		case c == '{':
			stack = append(stack, '}')
		case c == '[':
			stack = append(stack, ']')
		case (c == '}' || c == ']') && len(stack) > 0:
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return s[:k+1]
			}
		}
	}
	if inStr {
		s += `"`
	}
	for k := len(stack) - 1; k >= 0; k-- {
		s += string(stack[k])
	}
	return s
}

var plainChars = strings.NewReplacer("«", `"`, "»", `"`, "“", `"`, "”", `"`, "„", `"`, "’", "'", "‘", "'",
	"—", "-", "–", "-", " ", " ", "…", "...")

// Plain — одинаковые кавычки, тире и пробелы.
func Plain(s string) string {
	return strings.Join(strings.Fields(plainChars.Replace(s)), " ")
}

// Norm приводит текст к виду для сравнения цитат: Plain и нижний регистр.
func Norm(s string) string {
	return strings.ToLower(Plain(s))
}

// Truncate обрезает текст до n символов.
func Truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
