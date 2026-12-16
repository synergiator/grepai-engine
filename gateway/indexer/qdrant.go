package indexer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// qdrantClient creates the workspace collection at the right width.
//
// This exists because grepai creates the collection itself at 1536 and the
// configured model emits 1024. Measured 2026-12-09: every write then fails
// with "Vector dimension error: expected dim: 1536, got 1024", which surfaces
// as an indexing failure with no useful remedy. The workspace config key
// `dimensions` cannot fix it either, because it makes grepai send a
// `dimensions` field that the model rejects.
//
// Creating the collection first, at the width the model actually produces, is
// the one combination that works.
type qdrantClient struct {
	baseURL string
	http    *http.Client
	// uploadLimit is the largest upsert body the server will accept, learned
	// from its own refusal. Zero means "not yet known", in which case a first
	// attempt is made and a too-large reply teaches the real value.
	//
	// Learned rather than configured because the limit belongs to the server
	// (Qdrant's default is 32 MiB but it is configurable, and a proxy may impose
	// its own). A hardcoded guess is wrong the moment either changes.
	uploadLimit int
}

func newQdrantClient(endpoint string, port int) *qdrantClient {
	// The REST API is on 6333, one above the gRPC port grepai is given.
	restPort := port - 1
	if restPort <= 0 {
		restPort = 6333
	}
	base := strings.TrimRight(endpoint, "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	// An endpoint that already carries a port is taken as the REST address
	// verbatim: a caller naming a port means that port. Only a bare host gets
	// the derived one, so "qdrant" and "http://q:6333" both work and neither
	// produces "host:6333:6333".
	host := base[strings.Index(base, "://")+3:]
	hasPort := false
	if i := strings.LastIndex(host, ":"); i >= 0 && !strings.Contains(host[i:], "/") {
		hasPort = true
	}
	if hasPort {
		return &qdrantClient{baseURL: base, http: &http.Client{Timeout: 10 * time.Second}}
	}
	return &qdrantClient{
		baseURL: fmt.Sprintf("%s:%d", base, restPort),
		http:    &http.Client{Timeout: 10 * time.Second},
	}
}

func (q *qdrantClient) collectionURL(name string) string {
	return fmt.Sprintf("%s/collections/%s", q.baseURL, name)
}

// ensureCollection creates the collection at size when it is absent, and
// reports a mismatch rather than silently writing into the wrong width.
//
// A mismatch is not repaired here: an existing collection holds vectors, and
// deleting it would discard a working index. The error names the actual and
// expected sizes so the remedy is a decision rather than a guess.
func (q *qdrantClient) ensureCollection(name string, size int) error {
	resp, err := q.http.Get(q.collectionURL(name))
	if err != nil {
		return fmt.Errorf("qdrant unreachable at %s: %w", q.baseURL, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var got struct {
			Result struct {
				Config struct {
					Params struct {
						Vectors struct {
							Size int `json:"size"`
						} `json:"vectors"`
					} `json:"params"`
				} `json:"config"`
			} `json:"result"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&got); err != nil {
			return fmt.Errorf("read collection %s: %w", name, err)
		}
		actual := got.Result.Config.Params.Vectors.Size
		if actual != 0 && actual != size {
			return fmt.Errorf("collection %s is %d-dimensional but the model produces %d; "+
				"recreate it to change the width", name, actual, size)
		}
		// The collection exists, but a collection created by an older build (or
		// by grepai itself) carries no payload index on file_path. Backfill it
		// here so an existing workspace heals without an operator touching
		// qdrant by hand.
		return q.ensurePayloadIndex(name)
	case http.StatusNotFound:
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("check collection %s: %s: %s", name, resp.Status, strings.TrimSpace(string(body)))
	}

	payload, _ := json.Marshal(map[string]any{
		"vectors": map[string]any{"size": size, "distance": "Cosine"},
	})
	req, err := http.NewRequest(http.MethodPut, q.collectionURL(name), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp2, err := q.http.Do(req)
	if err != nil {
		return fmt.Errorf("create collection %s: %w", name, err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp2.Body, 512))
		return fmt.Errorf("create collection %s: %s: %s", name, resp2.Status, strings.TrimSpace(string(body)))
	}
	// A freshly created collection has no payload index, and grepai's
	// per-file GetDocument filters on file_path. Without the index every
	// document lookup full-scans the collection.
	return q.ensurePayloadIndex(name)
}

// ensurePayloadIndex creates the file_path keyword index if it is missing.
//
// Measured 2026-12-12 on a 278k-point, 8-segment workspace: the same
// file_path-filtered scroll took 2.35-3.46s without the index and 0.004-0.04s
// with it (60-880x). grepai's GetDocument filters on file_path for every file
// it examines, so without the index a 981-file repository pass spends 16-50
// minutes inside qdrant scans alone and never completes.
//
// Qdrant answers 200 for creating an index that already exists, so this is
// idempotent and safe to call on every reconcile. A predicate field whose type
// does not accept "keyword" (a text field) is reported rather than silently
// left unindexed, because the same silence is what hid this defect.
func (q *qdrantClient) ensurePayloadIndex(name string) error {
	url := q.collectionURL(name) + "/index?wait=true"
	payload, _ := json.Marshal(map[string]any{
		"field_name":   "file_path",
		"field_schema": "keyword",
	})
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.http.Do(req)
	if err != nil {
		return fmt.Errorf("create payload index on %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("create payload index on %s: %s: %s",
			name, resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// defaultUploadLimit is the batch size used before the server has told us its
// own limit. Qdrant's default body ceiling is 32 MiB; this stays under it with
// headroom, because the check is against marshalled JSON and a body one byte
// over still fails.
const defaultUploadLimit = 28 << 20

// upsertPointsBounded writes points in as many requests as the server's upload
// limit requires, learning that limit from a refusal.
//
// This exists because adopt used to serialise the whole copy into ONE request.
// Measured against the live collection, a 1024-dimension vector serialises to
// ~20 KB, so a 6,375-chunk worktree produced a ~520 MB body against a 32 MiB
// limit - the copy failed every time on exactly the repositories it exists for,
// and because adopt is best-effort the pass then embedded the whole tree anyway.
//
// Batching is by serialised SIZE rather than a fixed point count: the wire cost
// of a point depends on its vector width and payload, so a count that fits today
// breaks on a wider model or a larger chunk. Size is what the server constrains.
func (q *qdrantClient) upsertPointsBounded(collection string, points []map[string]any) error {
	for start := 0; start < len(points); {
		limit := q.uploadLimit
		if limit <= 0 {
			limit = defaultUploadLimit
		}
		end := start
		size := len(`{"points":[]}`)
		for end < len(points) {
			n := wireSize(points[end])
			if end > start && size+n > limit {
				break
			}
			size += n
			end++
		}
		if end == start {
			// A single point larger than the server will ever accept cannot be
			// written, and retrying smaller would loop forever.
			return fmt.Errorf("one point exceeds the %d-byte upload limit; cannot write it", limit)
		}
		err := q.upsertPoints(collection, points[start:end])
		if err == nil {
			start = end
			continue
		}
		// A refusal that names the server's real limit is information, not a
		// failure: adopt it and retry the same range with a batch that fits.
		// Only the FIRST request carries the guess, so this converges in one
		// extra attempt rather than degrading into a retry loop.
		learned := parseUploadLimit(err.Error())
		if learned <= 0 || (q.uploadLimit > 0 && learned >= q.uploadLimit) {
			return err
		}
		q.uploadLimit = learned
	}
	return nil
}

// parseUploadLimit reads the byte ceiling out of a Qdrant size refusal:
//
//	JSON payload (519920804 bytes) is larger than allowed (limit: 33554432 bytes)
//
// Returns 0 when the message does not carry a limit, so a different failure is
// never mistaken for a size hint.
func parseUploadLimit(msg string) int {
	const marker = "limit: "
	i := strings.Index(msg, marker)
	if i < 0 {
		return 0
	}
	rest := msg[i+len(marker):]
	end := strings.Index(rest, " bytes")
	if end < 0 {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest[:end]))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// wireSize is the serialised size of one point AS SENT, including the separating
// comma.
//
// It measures wireRow(point) rather than the flat point, because that is what
// the request body contains. Measuring the flat shape undercounts by the payload
// wrapper and the nesting, so a batch sized from it still trips the server's
// limit - the exact underestimate that made the learning retry loop fail.
func wireSize(point map[string]any) int {
	raw, err := json.Marshal(wireRow(point))
	if err != nil {
		// Charged pessimistically: upsertPoints will report the real encoding
		// failure properly, and a small batch is harmless where an oversized one
		// is a refused write.
		return 1 << 20
	}
	return len(raw) + 1
}

// collectionNameFor mirrors grepai's own derivation: workspace_<name>.
func collectionNameFor(workspace string) string {
	return "workspace_" + workspace
}
