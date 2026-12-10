// The OpenAI-compatible request handler.
//
// Everything here exists to keep one promise to grepai: it sees a working
// OpenAI embeddings endpoint, or it sees a real error with the provider's
// reason attached. In particular it never sees an empty 200, because an empty
// result later reads as "no matches" and there is no way to tell that apart
// from a genuine absence.
package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// responseBufferLimit bounds how much of a successful response is held in
// memory so its model name can be restored. A real response is a few hundred
// KB (2000 x 1024 floats is ~8 MB of JSON as the very worst case); beyond the
// limit the body is streamed unrewritten rather than buffered.
const responseBufferLimit = 32 << 20

// embeddingsRequest is the subset of the OpenAI request the adapter needs.
// Everything else is forwarded untouched, so a caller using fields the
// adapter does not know about still works.
type embeddingsRequest struct {
	Model string          `json:"model"`
	Input json.RawMessage `json:"input"`
}

func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/metrics":
		a.handleMetrics(w, r)
	case r.URL.Path == "/healthz":
		// Readiness: answering at all means config validated and the port
		// bound, which is what the wrapper waits for.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case r.URL.Path == "/v1/embeddings":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed", nil)
			return
		}
		a.handleEmbeddings(w, r)
	case r.URL.Path == "/v1/models":
		a.handleModels(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found", nil)
	}
}

// handleModels serves the configured model names from config. It deliberately
// does not proxy: model discovery should not depend on provider health, and
// an extra round trip buys nothing.
func (a *Adapter) handleModels(w http.ResponseWriter, r *http.Request) {
	ids := []string{}
	seen := map[string]bool{}
	for _, p := range []Provider{a.cfg.Primary, a.cfg.Fallback} {
		if p.Configured() && !seen[p.Model] {
			seen[p.Model] = true
			ids = append(ids, p.Model)
		}
	}
	type model struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list"}
	for _, id := range ids {
		out.Data = append(out.Data, model{ID: id, Object: "model"})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleEmbeddings performs one attempt against the selected provider.
//
// The body is buffered once and forwarded as a byte slice rather than a
// stream. That is what makes Stage 2's replay possible: forwarding r.Body
// directly would consume it, and the second attempt would send nothing.
func (a *Adapter) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	// Budget: the adapter must always answer before grepai's 60s ceiling, or
	// the caller abandons work the adapter is still doing. The overall
	// deadline is the backstop; the attempt deadline is what a single
	// provider call may take.
	ctx, cancel := context.WithTimeout(r.Context(), a.cfg.OverallTimeout)
	defer cancel()

	body, err := io.ReadAll(io.LimitReader(r.Body, a.cfg.MaxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body", nil)
		return
	}
	if int64(len(body)) > a.cfg.MaxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large", nil)
		return
	}

	var req embeddingsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "malformed JSON body", nil)
		return
	}
	if len(req.Input) == 0 {
		writeError(w, http.StatusBadRequest, "input is required", nil)
		return
	}

	provider, ok := a.selectProvider(ctx)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "no provider is healthy", nil)
		return
	}
	a.noteSelection(provider)

	a.attempt(ctx, w, provider, body, req.Model)
}

// attemptResult is one provider's answer to one request, before any decision.
type attemptResult struct {
	provider Provider
	// ok marks a 2xx whose body was read inside the attempt. The body is
	// buffered here rather than returned as a stream because the attempt
	// context is cancelled when this function returns: reading afterwards
	// fails with a context error, which surfaces as a bogus 502 on a request
	// the provider answered correctly.
	ok       bool
	header   http.Header
	body     []byte
	status   int
	errBody  []byte
	retryAft string
	err      error
	// failover says whether this outcome justifies trying the next provider.
	failover bool
}

// attempt serves the request, failing over at most once.
//
// The body is a byte slice, not a stream: the same bytes must reach the second
// provider. Forwarding r.Body directly would leave the second attempt with
// nothing to send, which surfaces as the fallback answering 400 while the
// caller is told the fallback is broken.
func (a *Adapter) attempt(ctx context.Context, w http.ResponseWriter, first Provider, body []byte, clientModel string) {
	results := make([]attemptResult, 0, 2)

	p := first
	for {
		r := a.tryProvider(ctx, p, body, clientModel)
		results = append(results, r)
		if !r.failover {
			break
		}
		next, ok := a.nextProvider(p)
		if !ok {
			break
		}
		log.Printf("adapter: provider %s returned %d, failing over to %s", p.Name, r.status, next.Name)
		a.noteFailover(p, next)
		p = next
	}

	// A successful attempt at the end of the chain is the common case and the
	// one that must be fastest.
	if last := results[len(results)-1]; last.ok {
		a.noteRequest(last.provider, last.status)
		a.passThrough(w, last, clientModel)
		return
	}

	a.writeAllFailed(w, results)
}

// tryProvider performs one provider call and classifies the outcome.
func (a *Adapter) tryProvider(ctx context.Context, p Provider, body []byte, clientModel string) attemptResult {
	// Admission happens before the attempt clock starts, not inside it. A
	// request held behind the pacer must not spend the caller's budget while it
	// waits, and must not consume the attempt timeout it will need to run.
	if err := a.pacer.Wait(ctx); err != nil {
		return attemptResult{
			provider: p,
			status:   http.StatusServiceUnavailable,
			err:      err,
		}
	}

	attemptCtx, cancel := context.WithTimeout(ctx, a.cfg.AttemptTimeout)
	defer cancel()

	resp, err := a.forward(attemptCtx, p, body, clientModel)
	if err != nil {
		log.Printf("adapter: provider %s transport error: %v", p.Name, err)
		a.noteRequest(p, http.StatusBadGateway)
		return attemptResult{
			provider: p,
			status:   http.StatusBadGateway,
			err:      err,
			failover: true,
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// Read inside the attempt: the context is cancelled on return.
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, responseBufferLimit+1))
		resp.Body.Close()
		if readErr != nil {
			log.Printf("adapter: provider %s response unreadable: %v", p.Name, readErr)
			a.noteRequest(p, http.StatusBadGateway)
			return attemptResult{provider: p, status: http.StatusBadGateway, err: readErr, failover: true}
		}
		a.markHealthy(p)
		return attemptResult{
			provider: p,
			ok:       true,
			header:   resp.Header.Clone(),
			body:     body,
			status:   resp.StatusCode,
		}
	}

	// Error bodies are small and are consumed here: the decision to fail over
	// needs the status, and a composed failure needs the text.
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()

	retryAfter := resp.Header.Get("Retry-After")
	if d, ok := parseRetryAfter(retryAfter); ok {
		a.setCooldown(p, d)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		// The provider's own signal is the only trustworthy statement about
		// its ceiling. Halving on it is what makes a wrong declared rpm safe.
		var d time.Duration
		if v, ok := parseRetryAfter(retryAfter); ok {
			d = v
		}
		a.pacer.NoteRateLimited(d)
	}
	log.Printf("adapter: provider %s returned %d", p.Name, resp.StatusCode)
	a.noteRequest(p, resp.StatusCode)
	if resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode >= 500 {
		a.markUnhealthy(p)
	}

	return attemptResult{
		provider: p,
		status:   resp.StatusCode,
		errBody:  errBody,
		retryAft: retryAfter,
		// 401 (credential), 429 (quota) and 5xx (outage) are worth trying
		// elsewhere. Any other 4xx is the caller's malformed request and
		// would fail identically, so it is returned without a second attempt.
		failover: resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode >= 500,
	}
}

// writeAllFailed reports every provider's reason.
//
// The status is not flattened to a blanket 502. If every provider said 429 the
// caller gets 429 with the shortest Retry-After, because pacing depends on that
// signal; if they failed the same way that status is the most informative; only
// a mixture becomes 502.
func (a *Adapter) writeAllFailed(w http.ResponseWriter, results []attemptResult) {
	failures := make([]providerFailure, 0, len(results))
	allSame := true
	all429 := true
	var shortest string
	for i, r := range results {
		detail := strings.TrimSpace(string(r.errBody))
		if r.err != nil {
			detail = "transport error"
		}
		failures = append(failures, providerFailure{Name: r.provider.Name, Status: r.status, Error: detail})
		if i > 0 && r.status != results[0].status {
			allSame = false
		}
		if r.status != http.StatusTooManyRequests {
			all429 = false
		} else if shortest == "" || retryAfterLess(r.retryAft, shortest) {
			shortest = r.retryAft
		}
	}

	if all429 {
		if shortest != "" {
			w.Header().Set("Retry-After", shortest)
		}
		writeError(w, http.StatusTooManyRequests, "all providers rate limited", failures)
		return
	}
	if allSame {
		writeError(w, results[0].status, "provider rejected the request", failures)
		return
	}
	writeError(w, http.StatusBadGateway, "all providers failed", failures)
}

// noteFailover records a provider switch.
func (a *Adapter) noteFailover(from, to Provider) {
	a.counters.mu.Lock()
	defer a.counters.mu.Unlock()
	a.counters.failovers++
	a.counters.failoverPairs[from.Name+"->"+to.Name]++
}

// parseRetryAfter accepts the delta-seconds form. An HTTP-date form is ignored
// rather than misparsed; the provider's next 429 will carry the hint again.
func parseRetryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// retryAfterLess reports whether a should be preferred over b as the shortest
// wait. An empty or unparseable value loses to a concrete one.
func retryAfterLess(a, b string) bool {
	da, oka := parseRetryAfter(a)
	db, okb := parseRetryAfter(b)
	if !oka {
		return false
	}
	if !okb {
		return true
	}
	return da < db
}

// passThrough writes a successful provider response to the caller, restoring
// the client's model name.
func (a *Adapter) passThrough(w http.ResponseWriter, r attemptResult, clientModel string) {
	body := r.body
	if len(body) <= responseBufferLimit {
		body = rewriteModel(body, clientModel)
	}
	copyHeaderMap(w, r.header)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.status)
	_, _ = w.Write(body)
}

// rewriteModel replaces the response's model field with the caller's name.
// A body that is not JSON, or has no model, is returned unchanged: this is a
// cosmetic correction and must never be a reason to fail a working response.
func rewriteModel(body []byte, model string) []byte {
	if model == "" {
		return body
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if _, ok := obj["model"]; !ok {
		return body
	}
	enc, err := json.Marshal(model)
	if err != nil {
		return body
	}
	obj["model"] = enc
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// forward sends the request to one provider. It rewrites the model to the
// provider's own name and sets Content-Length and GetBody so the same bytes
// can be replayed on a later attempt.
func (a *Adapter) forward(ctx context.Context, p Provider, body []byte, clientModel string) (*http.Response, error) {
	outBody, err := withModel(body, p.Model)
	if err != nil {
		return nil, err
	}

	u := *p.BaseURL
	u.Path = singleJoin(u.Path, "/embeddings")
	u.RawQuery = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(outBody))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(outBody))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(outBody)), nil
	}
	req.Header.Set("Content-Type", "application/json")
	if p.Authenticated {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	return a.client.Do(req)
}

// withModel returns body with its model field set to model, leaving every
// other field untouched.
func withModel(body []byte, model string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	enc, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	obj["model"] = enc
	return json.Marshal(obj)
}

// providerFailure is one provider's reason for not serving a request.
type providerFailure struct {
	Name   string `json:"name"`
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
}

type errorBody struct {
	Error struct {
		Message   string            `json:"message"`
		Providers []providerFailure `json:"providers,omitempty"`
	} `json:"error"`
}

// writeError emits the stable error schema. tests/ctx.sh surfaces a provider's
// status to the user, so the numeric status must be present, not paraphrased.
func writeError(w http.ResponseWriter, status int, message string, failures []providerFailure) {
	var b errorBody
	b.Error.Message = message
	b.Error.Providers = failures
	writeJSON(w, status, b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"message":"encoding failure"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// copyHeaderMap copies provider headers the caller may care about, skipping
// the ones the adapter owns.
func copyHeaderMap(w http.ResponseWriter, header http.Header) {
	for k, vs := range header {
		switch http.CanonicalHeaderKey(k) {
		case "Content-Length", "Content-Type", "Connection", "Transfer-Encoding":
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
}
