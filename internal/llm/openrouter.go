// Package llm asks OpenRouter for commit groupings and messages.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gitsync/gitsync/internal/changes"
	"github.com/gitsync/gitsync/internal/config"
)

// baseURL can be overridden with GITSYNC_API_BASE (useful for testing or a proxy).
var baseURL = func() string {
	if v := os.Getenv("GITSYNC_API_BASE"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://openrouter.ai/api/v1"
}()

// Commit is one proposed commit.
type Commit struct {
	Message string   `json:"message"`
	Files   []string `json:"files"`
}

type Request struct {
	Files  []changes.File // only non-excluded files
	Branch string
	Recent []string
	Single bool
	Hint   string // extra instruction from the user on regenerate
}

type Result struct {
	Commits []Commit
	Model   string
	Notes   []string // e.g. files the model forgot that were re-assigned
	Elapsed time.Duration
}

// ErrAuth means the API key was rejected; trying other models won't help.
var ErrAuth = errors.New("OpenRouter rejected the API key (401). Check api_key in config.json or OPENROUTER_API_KEY")

type Client struct {
	cfg  config.Config
	http *http.Client
}

func New(cfg config.Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second}}
}

// Generate asks several models at once (cfg.Parallel) and keeps the first
// usable answer; on failure it moves to the next models, then to discovered
// free models. progress (may be nil) receives human-readable status updates.
func (c *Client) Generate(ctx context.Context, req Request, progress func(string)) (Result, error) {
	if progress == nil {
		progress = func(string) {}
	}
	if c.cfg.APIKey == "" {
		return Result{}, errors.New("no OpenRouter API key: set OPENROUTER_API_KEY or api_key in config.json (run `gitsync --init`)")
	}
	start := time.Now()
	system, user := buildPrompt(c.cfg, req)
	par := max(1, c.cfg.Parallel)

	tried := map[string]bool{}
	var errs []string
	run := func(models []string, fillRouter bool) (Result, bool, error) {
		var queue []string
		for _, m := range models {
			if !tried[m] {
				tried[m] = true
				queue = append(queue, m)
			}
		}
		// openrouter/free picks a random free model per request, so extra
		// copies of it race different models against each other.
		if fillRouter && tried[routerModel] {
			for len(queue) < par {
				queue = append(queue, routerModel)
			}
		}
		for len(queue) > 0 {
			n := min(par, len(queue))
			res, ok, err := c.race(ctx, queue[:n], system, user, req, progress, &errs)
			if ok {
				res.Elapsed = time.Since(start)
			}
			if ok || err != nil {
				return res, ok, err
			}
			queue = queue[n:]
		}
		return Result{}, false, nil
	}

	if res, ok, err := run(c.cfg.Models, true); ok || err != nil {
		return res, err
	}
	if c.cfg.AutoDiscoverFreeModels {
		progress("looking up currently available free models …")
		if free, err := c.freeModels(ctx); err == nil {
			if res, ok, err := run(free, false); ok || err != nil {
				return res, err
			}
		} else {
			errs = append(errs, "model list: "+err.Error())
		}
	}
	tip := "\n\nRun `git ai --debug` to save the raw replies to " + DebugLogPath()
	if c.cfg.Debug {
		tip = "\n\nRaw replies saved to " + DebugLogPath()
	}
	return Result{}, fmt.Errorf("every model failed:\n  %s%s", strings.Join(errs, "\n  "), tip)
}

const routerModel = "openrouter/free"

type attempt struct {
	model string
	res   Result
	err   error
}

// race sends the request to every model in batch at once and returns the first usable answer.
func (c *Client) race(ctx context.Context, batch []string, system, user string, req Request, progress func(string), errs *[]string) (Result, bool, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if len(batch) == 1 {
		progress("asking " + batch[0] + " …")
	} else {
		progress(fmt.Sprintf("asking %d models at once: %s …", len(batch), strings.Join(batch, ", ")))
	}
	ch := make(chan attempt, len(batch))
	for _, m := range batch {
		go func(m string) {
			content, used, err := c.chat(rctx, m, system, user)
			if err != nil {
				ch <- attempt{model: m, err: err}
				return
			}
			res, err := parse(content, req)
			if err != nil {
				err = fmt.Errorf("unusable answer from %s: %w", used, err)
			}
			res.Model = used
			ch <- attempt{model: m, res: res, err: err}
		}(m)
	}
	pending := len(batch)
	for i := 0; i < len(batch); i++ {
		a := <-ch
		pending--
		if a.err == nil {
			return a.res, true, nil
		}
		if errors.Is(a.err, ErrAuth) {
			return Result{}, false, a.err
		}
		if ctx.Err() != nil {
			return Result{}, false, ctx.Err()
		}
		*errs = append(*errs, fmt.Sprintf("%s: %v", a.model, a.err))
		if pending > 0 {
			progress(fmt.Sprintf("%s failed (%s), still waiting on %d …", a.model, short(a.err.Error()), pending))
		} else {
			progress(fmt.Sprintf("%s failed (%s), trying next …", a.model, short(a.err.Error())))
		}
	}
	return Result{}, false, nil
}

func short(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 70 {
		return s[:70] + "…"
	}
	return s
}

func (c *Client) do(ctx context.Context, method, url string, body any) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("HTTP-Referer", "https://github.com/gitsync")
	req.Header.Set("X-Title", "gitsync")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return data, resp.StatusCode, err
}

func (c *Client) chat(ctx context.Context, model, system, user string) (string, string, error) {
	body := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0.2,
		// Reasoning models spend tokens "thinking" before answering; leave plenty of room
		// and ask them to keep the thinking short. Models that don't support these ignore them.
		"max_tokens":      16000,
		"response_format": map[string]string{"type": "json_object"},
	}
	if e := c.cfg.ReasoningEffort; e != "" && e != "default" {
		body["reasoning"] = map[string]any{"effort": e}
	}
	var (
		data   []byte
		status int
		err    error
	)
	for attempt := 0; attempt < 2; attempt++ {
		data, status, err = c.do(ctx, "POST", baseURL+"/chat/completions", body)
		c.debug(model, status, data, err)
		if err != nil || status != 429 || attempt == 1 {
			break
		}
		// rate limited: wait a moment and retry once before moving to the next model
		select {
		case <-time.After(4 * time.Second):
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}
	if err != nil {
		return "", "", err
	}
	if status == 401 {
		return "", "", ErrAuth
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message  string `json:"message"`
			Metadata struct {
				Raw string `json:"raw"`
			} `json:"metadata"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", "", fmt.Errorf("HTTP %d: %s", status, short(string(data)))
	}
	if out.Error != nil {
		msg := out.Error.Message
		if out.Error.Metadata.Raw != "" {
			msg += ": " + out.Error.Metadata.Raw
		}
		return "", "", fmt.Errorf("HTTP %d: %s", status, short(msg))
	}
	if status >= 400 {
		return "", "", fmt.Errorf("HTTP %d", status)
	}
	if len(out.Choices) == 0 {
		return "", "", errors.New("empty response (no choices)")
	}
	ch := out.Choices[0]
	content := ch.Message.Content
	// Some reasoning models put the final JSON in the reasoning field.
	if strings.TrimSpace(content) == "" && strings.Contains(ch.Message.Reasoning, `"commits"`) {
		content = ch.Message.Reasoning
	}
	if strings.TrimSpace(content) == "" {
		why := "empty response"
		if ch.FinishReason == "length" {
			why += " (ran out of tokens while thinking)"
		} else if ch.FinishReason != "" {
			why += " (finish_reason=" + ch.FinishReason + ")"
		}
		return "", "", errors.New(why)
	}
	used := out.Model
	if used == "" {
		used = model
	}
	return content, used, nil
}

// debug appends raw replies to <temp>/gitsync-debug.log when debugging is on.
func (c *Client) debug(model string, status int, data []byte, err error) {
	if !c.cfg.Debug {
		return
	}
	debugMu.Lock()
	defer debugMu.Unlock()
	f, ferr := os.OpenFile(DebugLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "===== %s  model=%s  status=%d  err=%v\n%s\n\n", time.Now().Format(time.RFC3339), model, status, err, data)
}

var debugMu sync.Mutex

func DebugLogPath() string { return filepath.Join(os.TempDir(), "gitsync-debug.log") }

// freeModels lists ":free" models with a decent context window. Models that
// support JSON output come first, then larger context windows.
func (c *Client) freeModels(ctx context.Context) ([]string, error) {
	data, status, err := c.do(ctx, "GET", baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	var out struct {
		Data []struct {
			ID            string   `json:"id"`
			ContextLength int      `json:"context_length"`
			Params        []string `json:"supported_parameters"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	type m struct {
		id   string
		ctx  int
		json bool
	}
	var list []m
	for _, d := range out.Data {
		if !strings.HasSuffix(d.ID, ":free") || d.ContextLength < 32000 {
			continue
		}
		js := false
		for _, p := range d.Params {
			if p == "response_format" || p == "structured_outputs" {
				js = true
			}
		}
		list = append(list, m{d.ID, d.ContextLength, js})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].json != list[j].json {
			return list[i].json
		}
		return list[i].ctx > list[j].ctx
	})
	var ids []string
	for i := 0; i < len(list) && i < 6; i++ {
		ids = append(ids, list[i].id)
	}
	if len(ids) == 0 {
		return nil, errors.New("no free models found")
	}
	return ids, nil
}

func buildPrompt(cfg config.Config, req Request) (string, string) {
	var sys strings.Builder
	sys.WriteString("You write git commit messages for a developer. You receive the uncommitted changes of a repository and must decide how to group them into commits and write a message for each.\n\n")
	sys.WriteString("COMMIT MESSAGE STYLE:\n")
	sys.WriteString(cfg.Style)
	sys.WriteString("\n\nGROUPING RULES:\n")
	if req.Single {
		sys.WriteString("- Put ALL files into exactly ONE commit.\n")
	} else {
		sys.WriteString(fmt.Sprintf("- Group files into logical commits: one commit per independent change (a feature, a fix, a refactor, docs, config...). Use between 1 and %d commits. Do not split a single change across commits; prefer fewer commits when changes are related.\n", cfg.MaxCommits))
		sys.WriteString("- Order commits so that earlier ones do not depend on later ones.\n")
	}
	sys.WriteString("- Files are numbered. Refer to files ONLY by their number. Every number must appear in exactly one commit.\n")
	sys.WriteString("- Base messages on what the diff actually does. Never invent changes.\n\n")
	sys.WriteString("OUTPUT FORMAT: reply with ONLY a JSON object, no prose, no markdown fences:\n")
	sys.WriteString(`{"commits":[{"message":"type(scope): subject\n\n- bullet\n- bullet","files":[1,2,5]}]}`)
	sys.WriteString("\nUse \\n inside the message string for line breaks.")

	var u strings.Builder
	if req.Branch != "" {
		fmt.Fprintf(&u, "Branch: %s\n", req.Branch)
	}
	if len(req.Recent) > 0 {
		u.WriteString("Recent commit subjects in this repo (for context on scopes and vocabulary; the STYLE above wins):\n")
		for _, s := range req.Recent {
			u.WriteString("  " + s + "\n")
		}
	}
	if req.Hint != "" {
		fmt.Fprintf(&u, "\nExtra instruction from the developer: %s\n", req.Hint)
	}
	u.WriteString("\nFILES TO COMMIT:\n")
	for i, f := range req.Files {
		fmt.Fprintf(&u, "%d. %s (%s)\n", i+1, f.Path, f.Kind)
	}
	u.WriteString("\nCHANGES:\n")
	for i, f := range req.Files {
		fmt.Fprintf(&u, "\n=== %d. %s ===\n", i+1, f.Path)
		if f.Mode == changes.SendDiff && f.Diff != "" {
			u.WriteString(f.Diff)
		} else {
			u.WriteString("[diff not shown: " + f.Summary() + "]\n")
		}
	}
	return sys.String(), u.String()
}

var (
	thinkRe = regexp.MustCompile(`(?s)<(think|thinking|reasoning)>.*?</(think|thinking|reasoning)>`)
	fenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")
)

func parse(content string, req Request) (Result, error) {
	content = thinkRe.ReplaceAllString(content, "")
	if m := fenceRe.FindStringSubmatch(content); m != nil && strings.Contains(m[1], "commits") {
		content = m[1]
	}
	// Find the object that holds "commits" (models sometimes add prose around it).
	start := -1
	if k := strings.Index(content, `"commits"`); k >= 0 {
		start = strings.LastIndex(content[:k], "{")
	}
	if start < 0 {
		start = strings.Index(content, "{")
	}
	if start < 0 {
		return Result{}, errors.New("no JSON object in reply")
	}
	var raw struct {
		Commits []struct {
			Message string            `json:"message"`
			Files   []json.RawMessage `json:"files"`
		} `json:"commits"`
	}
	// Decoder stops at the end of the first complete object, ignoring trailing text.
	if err := json.NewDecoder(strings.NewReader(content[start:])).Decode(&raw); err != nil {
		return Result{}, fmt.Errorf("bad JSON: %w", err)
	}

	known := map[string]bool{}
	for _, f := range req.Files {
		known[f.Path] = true
	}
	norm := func(p string) string {
		p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
		p = strings.TrimPrefix(p, "./")
		if known[p] {
			return p
		}
		// tolerate the model dropping a leading directory or similar
		for k := range known {
			if strings.HasSuffix(k, "/"+p) || strings.HasSuffix(p, "/"+k) {
				return k
			}
		}
		return ""
	}

	byNum := func(n int) string {
		if n >= 1 && n <= len(req.Files) {
			return req.Files[n-1].Path
		}
		return ""
	}

	var res Result
	seen := map[string]bool{}
	for _, c := range raw.Commits {
		msg := cleanMessage(c.Message)
		if msg == "" {
			continue
		}
		var files []string
		for _, rf := range c.Files {
			p := ""
			var n int
			var str string
			if json.Unmarshal(rf, &n) == nil {
				p = byNum(n)
			} else if json.Unmarshal(rf, &str) == nil {
				if _, err := fmt.Sscan(strings.TrimSpace(str), &n); err == nil && byNum(n) != "" && !strings.ContainsAny(str, "/.") {
					p = byNum(n)
				} else {
					p = norm(str)
				}
			}
			if k := p; k != "" && !seen[k] {
				seen[k] = true
				files = append(files, k)
			}
		}
		if len(files) == 0 {
			continue
		}
		res.Commits = append(res.Commits, Commit{Message: msg, Files: files})
	}
	if len(res.Commits) == 0 {
		return Result{}, errors.New("no usable commits in reply")
	}
	if req.Single && len(res.Commits) > 1 {
		merged := Commit{Message: res.Commits[0].Message}
		for _, c := range res.Commits {
			merged.Files = append(merged.Files, c.Files...)
		}
		res.Commits = []Commit{merged}
	}
	// Any file the model forgot goes into the last commit.
	last := &res.Commits[len(res.Commits)-1]
	for _, f := range req.Files {
		if !seen[f.Path] {
			last.Files = append(last.Files, f.Path)
			res.Notes = append(res.Notes, fmt.Sprintf("%s was not assigned by the model; added to the last commit", f.Path))
		}
	}
	return res, nil
}

func cleanMessage(m string) string {
	m = strings.ReplaceAll(m, "\r\n", "\n")
	m = strings.Trim(m, " \n\t\"`")
	lines := strings.Split(m, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	// ensure a blank line between subject and body
	if len(lines) > 1 && lines[1] != "" {
		lines = append([]string{lines[0], ""}, lines[1:]...)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
