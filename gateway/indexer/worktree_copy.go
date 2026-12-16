package indexer

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// scrollPageSize bounds one scroll request. A parent project commonly holds tens
// of thousands of chunks, so the copy pages instead of asking for everything at
// once; Qdrant caps a page regardless, and reading one page then reporting
// success is the partial-copy bug this size exists to make impossible.
const scrollPageSize = 256

// sha256Hex is the digest form grepai records per point as file_hash.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// nowUTC is the completion timestamp form index-meta.json stores.
func nowUTC() time.Time { return time.Now().UTC() }

// scrollProject reads every point belonging to a project's payload prefix.
func (q *qdrantClient) scrollProject(collection, projectName string) ([]map[string]any, error) {
	var all []map[string]any
	var offset any
	for {
		body := map[string]any{
			"limit":        scrollPageSize,
			"with_payload": true,
			// The vector is required: the copy writes it verbatim, so a scroll
			// without vectors would produce points with no embedding.
			"with_vector": true,
			"filter": map[string]any{
				"must": []map[string]any{
					{"key": "file_path", "match": map[string]any{"prefix": projectPrefix(projectName)}},
				},
			},
		}
		if offset != nil {
			body["offset"] = offset
		}
		raw, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPost, q.collectionURL(collection)+"/points/scroll", bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := q.http.Do(req)
		if err != nil {
			return nil, err
		}
		var got struct {
			Result struct {
				Points []struct {
					ID      any            `json:"id"`
					Payload map[string]any `json:"payload"`
					Vector  any            `json:"vector"`
				} `json:"points"`
				NextPageOffset any `json:"next_page_offset"`
			} `json:"result"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&got)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("scroll %s: %w", projectName, err)
		}
		// Qdrant returns {id, payload, vector}; the rest of this file works on a
		// payload. Measured defect this prevents: reading file_path at the top
		// level made every real point look payload-less, so adopt reviewed 12
		// real points, saw none, copied nothing and still stamped the project as
		// indexed - a silent empty index.
		for _, row := range got.Result.Points {
			pt := make(map[string]any, len(row.Payload)+2)
			for k, v := range row.Payload {
				pt[k] = v
			}
			pt["id"] = row.ID
			if row.Vector != nil {
				pt["vector"] = row.Vector
			}
			all = append(all, pt)
		}
		if got.Result.NextPageOffset == nil || len(got.Result.Points) == 0 {
			return all, nil
		}
		offset = got.Result.NextPageOffset
	}
}

// wireRow translates one point into the shape Qdrant accepts.
//
// The wire format is {id, payload, vector}; this package carries payload keys at
// the top level with the embedding under "vector", so the translation happens
// here and nowhere else.
//
// It is a named function because the upload-size estimate must measure the bytes
// that are actually sent. Estimating the flat point instead undercounts it - the
// nesting and the payload wrapper are not free - and a batch sized from the
// wrong shape still exceeds the server's limit, which is a bug this cost once.
func wireRow(p map[string]any) map[string]any {
	row := map[string]any{"payload": map[string]any{}}
	payload := row["payload"].(map[string]any)
	for k, v := range p {
		switch k {
		case "vector":
			row["vector"] = v
		case "id":
			row["id"] = v
		default:
			payload[k] = v
		}
	}
	return row
}

// upsertPoints writes points as-is. The caller supplies the payload and vector.
func (q *qdrantClient) upsertPoints(collection string, points []map[string]any) error {
	wire := make([]map[string]any, 0, len(points))
	for _, p := range points {
		wire = append(wire, wireRow(p))
	}
	raw, err := json.Marshal(map[string]any{"points": wire})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, q.collectionURL(collection)+"/points?wait=true", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("upsert %d points: %s: %s", len(points), resp.Status, strings.TrimSpace(string(out)))
	}
	return nil
}

// newPointID returns a random UUIDv4, matching the id form grepai stores.
func newPointID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// adoption is what an adopt run did, so a caller can report it instead of
// inferring success from the absence of an error.
type adoption struct {
	// ParentName and ChildName are the workspace project names involved.
	ParentName string
	ChildName  string
	// Copied is the number of points written under the worktree prefix.
	Copied int
	// Embedded is the number of files the worktree changed and that still need
	// a real pass. Zero means the copy is complete on its own.
	Embedded int
	// FilesReviewed is how many parent files were compared, which makes
	// "copied nothing" distinguishable from "looked at nothing".
	FilesReviewed int
	// Existing is how many files the worktree already held before this run, so
	// a re-adopt reports "nothing to do" instead of appearing to be a no-op bug.
	Existing int
}

// fileContentHash is the identity grepai records per point as file_hash.
//
// Measured against a live point: payload file_hash equals sha256 of the file
// bytes. Reusing it as the copy's eligibility key is what stops a worktree from
// being served its parent's vectors for content it changed.
func fileContentHash(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return sha256Hex(raw), nil
}

// fileMatchesWorktree reports whether the worktree file at childPath is
// byte-identical to the content the parent indexed.
//
// A missing child file is not copyable: the worktree deleted it, so keeping the
// parent's vectors would resurrect a file that no longer exists there.
func fileMatchesWorktree(childPath, parentHash string) (bool, string) {
	got, err := fileContentHash(childPath)
	if err != nil {
		return false, "absent"
	}
	if got != parentHash {
		return false, "changed"
	}
	return true, ""
}

// worktreeParentPath returns the repository a worktree was cut from.
//
// The .git file of a worktree is a pointer, "gitdir: <parent>/.git/worktrees/
// <name>", so it names the parent repository outright. That is the only
// trustworthy source: the directory name is a convention, and the convention
// is not reliable. Measured across the live registry (173 worktrees), the
// enclosing "...-worktrees" directory disagreed with the real parent for 170 of
// them - worktrees were created from one branch of a repo and later moved or
// grouped under another repo's worktrees directory - so resolving by name
// reaches a project that is not this worktree's parent.
//
// Falling back to the directory convention keeps the three worktrees whose .git
// is absent or unparseable working, and they are then subject to the registry
// check in resolveProjectNames, which refuses an unknown name.
func worktreeParentPath(worktreePath string) (string, bool) {
	if parent, ok := parentFromGitFile(worktreePath); ok {
		return parent, true
	}
	return worktreeParentByConvention(worktreePath)
}

// parentFromGitFile reads the worktree's .git pointer.
//
// Only the worktree form is accepted: a gitdir that does not sit under
// "<repo>/.git/worktrees/<name>" is a plain checkout, a submodule, or a
// separate git dir, none of which identify a worktree parent.
func parentFromGitFile(worktreePath string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
	const marker = "gitdir:"
	if !strings.HasPrefix(line, marker) {
		return "", false
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(line, marker))
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(worktreePath, gitdir)
	}
	// <parent>/.git/worktrees/<name>
	const sep = "/.git/worktrees/"
	slash := filepath.ToSlash(gitdir)
	idx := strings.Index(slash, sep)
	if idx <= 0 {
		return "", false
	}
	parent := filepath.FromSlash(slash[:idx])
	if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
		return "", false
	}
	return parent, true
}

// worktreeParentByConvention derives the parent from <parent>-worktrees/<branch>.
//
// Used only when the .git pointer is unavailable. The marker must be the
// second-to-last segment, which stops a bare ".../a-worktrees" (no worktree
// yet) and a repository checked out INSIDE a worktrees directory
// (…/a-worktrees/b/some-repo) from being misread.
func worktreeParentByConvention(worktreePath string) (string, bool) {
	parts := strings.Split(filepath.ToSlash(worktreePath), "/")
	for i, part := range parts {
		if part == "-worktrees" || part == "-worktree" {
			continue
		}
		if strings.HasSuffix(part, "-worktrees") || strings.HasSuffix(part, "-worktree") {
			parent := strings.TrimSuffix(strings.TrimSuffix(part, "-worktrees"), "-worktree")
			if parent == "" || i == 0 {
				return "", false
			}
			if i+2 != len(parts) || parts[i+1] == "" {
				return "", false
			}
			return filepath.ToSlash(strings.Join(parts[:i], "/")) + "/" + parent, true
		}
	}
	return "", false
}

// resolveProjectNames maps a worktree and its parent to the project names the
// workspace actually stores vectors under.
//
// Both directions matter and neither is a path basename:
//
//   - child: discovery names a project from its registry entry, qualifying a
//     colliding basename with parent segments. Measured live, 15 of 173
//     worktrees are named something their basename does not say (two distinct
//     tagcli-20261129, four distinct structured-69e3a7ea).
//   - parent: the registry is keyed by path, so the parent's name is whatever
//     the entry at the parent's path says.
//
// A missing entry is an error rather than a guess: copying under a name nothing
// searches is a silent no-op that still stamps the worktree indexed.
func resolveProjectNames(cfg Config, worktreePath string) (parentName, childName, parentPath string, err error) {
	parentPath, ok := worktreeParentPath(worktreePath)
	if !ok {
		return "", "", "", fmt.Errorf(
			"adopt: %s is not a worktree (no .git pointer to <parent>/.git/worktrees/<name> and no <parent>-worktrees/<branch> path)", worktreePath)
	}
	if cfg.RegistryPath == "" {
		// No registry to consult: fall back to names, which is what the
		// convention supports.
		return filepath.Base(parentPath), filepath.Base(filepath.Clean(worktreePath)), parentPath, nil
	}
	doc, rerr := readRegistry(cfg.RegistryPath)
	if rerr != nil {
		return "", "", "", fmt.Errorf("adopt: read workspace registry: %w", rerr)
	}
	ws, ok := doc.Workspaces[cfg.Workspace]
	if !ok {
		return "", "", "", fmt.Errorf("adopt: workspace %q is missing from the registry", cfg.Workspace)
	}
	byPath := make(map[string]string, len(ws.Projects))
	for _, p := range ws.Projects {
		byPath[filepath.Clean(p.Path)] = p.Name
	}
	parentName = byPath[filepath.Clean(parentPath)]
	if parentName == "" {
		return "", "", "", fmt.Errorf(
			"adopt: parent %s of worktree %s is not a registered project in workspace %q", parentPath, worktreePath, cfg.Workspace)
	}
	// The worktree is usually registered already, because discovery runs before
	// a copy is requested. When it is not, apply the same naming rule discovery
	// uses against the projects that exist, so the name the copy writes under is
	// the name the next reconcile will choose.
	childName = byPath[filepath.Clean(worktreePath)]
	if childName == "" {
		repos := make([]Repo, 0, len(ws.Projects)+1)
		for _, p := range ws.Projects {
			repos = append(repos, Repo{Path: p.Path, Name: p.Name})
		}
		repos = append(repos, Repo{Path: worktreePath})
		assignNames(repos)
		for _, r := range repos {
			if filepath.Clean(r.Path) == filepath.Clean(worktreePath) {
				childName = r.Name
				break
			}
		}
	}
	if childName == "" {
		return "", "", "", fmt.Errorf("adopt: cannot determine a project name for worktree %s", worktreePath)
	}
	return parentName, childName, parentPath, nil
}

// buildCopyBatchSkipping decides which of the parent's points may be reused in
// the worktree and returns them repointed.
//
// This is the step that keeps the copy honest. A worktree exists because it
// diverges, so a file whose bytes differ from the parent's must be left out: the
// parent's vector describes text that is not there. Skipped files are counted so
// the caller can report that a real pass is still needed, rather than presenting
// a partial copy as a complete index.
//
// alreadyPresent holds the files the child already indexes, keyed by path
// relative to the project root.
//
// The skip is what makes adopt repeatable. Every copied point gets a fresh id, so
// a second run would otherwise write a second identical set of chunks and the
// worktree would return each match twice with no error anywhere. A file already
// present in the child is never overwritten either: it belongs to a real pass,
// which may hold newer content than the parent.
func buildCopyBatchSkipping(parentPoints []map[string]any, parentName, childName, worktreePath string, alreadyPresent map[string]bool) (batch []map[string]any, filesReviewed, skippedFiles int) {
	if parentName == "" || childName == "" || parentName == childName {
		return nil, 0, 0
	}

	// Group by file so each file's identity is checked once rather than once per
	// chunk; a file commonly holds ~20 chunks.
	byFile := map[string][]map[string]any{}
	var order []string
	for _, p := range parentPoints {
		fp, _ := p["file_path"].(string)
		if fp == "" {
			continue
		}
		if _, seen := byFile[fp]; !seen {
			order = append(order, fp)
		}
		byFile[fp] = append(byFile[fp], p)
	}
	filesReviewed = len(order)

	parentPrefix := projectPrefix(parentName)
	childPrefix := projectPrefix(childName)

	for _, parentPath := range order {
		pts := byFile[parentPath]
		rel := strings.TrimPrefix(parentPath, parentPrefix)
		childPath := filepath.Join(worktreePath, filepath.FromSlash(rel))

		parentHash, _ := pts[0]["file_hash"].(string)
		// Identity is checked BEFORE the already-present skip, because the two
		// answer different questions and the skip used to answer for both.
		//
		// "The child has points for this path" does not mean they describe the
		// file that is there now: a worktree that was adopted once and then
		// worked in has points for the OLD bytes. Skipping on presence alone
		// reported need_embedding=0 for a file whose content differs from
		// everything indexed, so no pass was owed and the divergence was
		// invisible - the same failure as stamping the whole tree, one layer
		// down. Measured: second adopt after one edit reported 0, not 1.
		//
		// A point with no recorded hash is rejected here without a special
		// case: an absent hash can never equal a real digest.
		if ok, _ := fileMatchesWorktree(childPath, parentHash); !ok {
			skippedFiles++
			continue
		}
		if alreadyPresent[rel] {
			// The child already indexes exactly this content; copying it again
			// would duplicate chunks rather than improve the index.
			continue
		}

		childPayloadPath := childPrefix + rel
		for _, p := range pts {
			cp := make(map[string]any, len(p))
			for k, v := range p {
				cp[k] = v
			}
			cp["file_path"] = childPayloadPath
			batch = append(batch, cp)
		}
	}
	return batch, filesReviewed, skippedFiles
}

// assignFreshIDs gives every point a new id.
//
// This is not cosmetic. Measured failure: adopt copied points carrying the
// parent's ids, and a real collection upserts by id, so the worktree's payload
// replaced the parent's chunk - the parent's index was destroyed by adopting a
// child. A fresh id keeps the two projects independent, and a later real pass
// over the child deletes the child's points by file_path, so nothing is
// orphaned either.
func assignFreshIDs(points []map[string]any) error {
	for _, p := range points {
		id, err := newPointID()
		if err != nil {
			return err
		}
		p["id"] = id
	}
	return nil
}

// adoptWorktreeIndex copies an existing parent index onto a freshly created
// worktree, then stamps the bookkeeping so the drift sweep treats the copy as
// current instead of immediately reindexing it.
//
// Why this is worth doing: measured on a 200-file repository, a fresh worktree
// with no points reuses every unchanged embedding from its parent in 1.0s
// versus 3.9s cold, because grepai keys reuse on content hash rather than path.
// The copy skips even that, writing vectors without a single embed call. That
// matters because embedding is paced at 9 requests/minute, so the scarce
// resource is embed calls, not vector bytes.
//
// Why the stamps cannot be skipped: index-meta.json answers "was this indexed"
// and index-state.json answers "does the index match disk". Write only the
// first and the project reads as stale on the next sweep, which re-embeds
// everything the copy just saved. Both are written here from the worktree's own
// tree, because the fingerprint is computed from disk.
func adoptWorktreeIndex(cfg Config, parentName, childName, worktreePath string) (adoption, error) {
	res := adoption{ParentName: parentName, ChildName: childName}

	if parentName == "" || childName == "" {
		return res, fmt.Errorf("adopt: parent and worktree project names are required")
	}
	if parentName == childName {
		return res, fmt.Errorf("adopt: %q is the parent's own project name", childName)
	}
	if fi, err := os.Stat(worktreePath); err != nil || !fi.IsDir() {
		return res, fmt.Errorf("adopt: worktree %s is not a directory", worktreePath)
	}

	q := newQdrantClient(cfg.QdrantEndpoint, cfg.QdrantPort)
	collection := collectionNameFor(cfg.Workspace)

	// The parent must already hold points; adopting an unindexed parent copies
	// nothing and would stamp the worktree as current while it is empty.
	parentPoints, err := q.scrollProject(collection, parentName)
	if err != nil {
		return res, fmt.Errorf("adopt: read parent %q: %w", parentName, err)
	}
	if len(parentPoints) == 0 {
		return res, fmt.Errorf("adopt: parent %q has no indexed points", parentName)
	}

	// What the child already holds, so a repeated adopt writes nothing rather
	// than duplicating every chunk.
	existing, err := q.scrollProject(collection, childName)
	if err != nil {
		return res, fmt.Errorf("adopt: read existing worktree points: %w", err)
	}
	alreadyPresent := map[string]bool{}
	childPrefix := projectPrefix(childName)
	for _, p := range existing {
		if fp, _ := p["file_path"].(string); strings.HasPrefix(fp, childPrefix) {
			alreadyPresent[strings.TrimPrefix(fp, childPrefix)] = true
		}
	}
	res.Existing = len(alreadyPresent)

	// Group the parent's points by file so each file's identity is checked once
	// rather than once per chunk (a file commonly holds ~20 chunks).
	batch, filesReviewed, skipped := buildCopyBatchSkipping(parentPoints, parentName, childName, worktreePath, alreadyPresent)
	res.FilesReviewed = filesReviewed
	res.Embedded = skipped

	// A parent with points and files reviewed, yet nothing copyable, means the
	// copy did not work: the worktree diverged from every file, or the parent's
	// payloads could not be read. Stamping that state is the silent empty index -
	// the project claims to be indexed, holds no vectors, and the drift sweep
	// skips it because the fingerprint matches disk.
	// The distinction that matters: an EMPTY worktree that copies nothing is
	// broken, while an already-populated one that copies nothing is simply up to
	// date. Treating both alike either hides the silent empty index or makes
	// re-adopting a populated worktree fail.
	if len(batch) == 0 && filesReviewed > 0 && res.Existing == 0 {
		return res, fmt.Errorf(
			"adopt: none of the parent's %d file(s) could be copied (parent %q holds %d point(s)); the worktree would be stamped indexed while empty",
			filesReviewed, parentName, len(parentPoints))
	}

	if len(batch) > 0 {
		if err := assignFreshIDs(batch); err != nil {
			return res, fmt.Errorf("adopt: assign ids to %d copied points: %w", len(batch), err)
		}
		if err := q.upsertPointsBounded(collection, batch); err != nil {
			return res, fmt.Errorf("adopt: write %d copied points: %w", len(batch), err)
		}
	}
	res.Copied = len(batch)

	// Stamp completion and the fingerprint the sweep will compare against.
	indexed, err := readIndexed(cfg.IndexedPath)
	if err != nil {
		return res, fmt.Errorf("adopt: read pass completion: %w", err)
	}
	indexed[worktreePath] = nowUTC()
	if err := writeIndexJSON(cfg.IndexedPath, indexed); err != nil {
		return res, fmt.Errorf("adopt: record pass completion: %w", err)
	}

	// The fingerprint is deliberately NOT recorded when files were left behind.
	//
	// A copy is partial by construction: it carries only the files whose bytes
	// match the parent, and reports the rest as need_embedding. Recording a
	// fingerprint of the whole tree would claim the tree is current, and the
	// drift sweep compares exactly that - so the divergent files would be
	// embedded by no pass at all while the project answered searches with the
	// parent's vectors for text it does not contain. Measured: stale() returned
	// false immediately after adopting a tree with one diverged file.
	//
	// Leaving no record is the honest state ("nothing shows this worktree
	// current") and it self-heals: the next reconcile finds it stale with the
	// unrecorded reason and queues it at the backfill rank, behind repositories
	// whose trees provably moved. A complete copy records the fingerprint
	// normally, because then the stamp is true.
	if res.Embedded == 0 {
		fp, err := fingerprintOf(worktreePath, cfg.ExcludeDirs)
		if err != nil {
			return res, fmt.Errorf("adopt: fingerprint worktree: %w", err)
		}
		state, err := loadIndexState(cfg.StateRecordPath)
		if err != nil {
			return res, fmt.Errorf("adopt: read index state: %w", err)
		}
		if err := state.record(worktreePath, fp); err != nil {
			return res, fmt.Errorf("adopt: record fingerprint: %w", err)
		}
	} else {
		state, err := loadIndexState(cfg.StateRecordPath)
		if err != nil {
			return res, fmt.Errorf("adopt: read index state: %w", err)
		}
		if err := state.forget(worktreePath); err != nil {
			return res, fmt.Errorf("adopt: clear fingerprint: %w", err)
		}
		// No queue write here, deliberately. Reconcile already queues a
		// repository that is indexed but unrecorded, at the backfill rank, and
		// it does so under queueMu - the lock adopt cannot hold while it is
		// itself running inside a reconcile. Clearing the record is the whole
		// contribution: it puts the worktree in the state that sweep exists to
		// handle, and TestReconcileCompletesAWorktreeAdoptLeftPartiallyCopied pins
		// that the hand-off actually happens.
	}

	log.Printf("indexer: adopted %s -> %s: %d points copied, %d file(s) still need embedding (of %d reviewed)",
		parentName, childName, res.Copied, res.Embedded, res.FilesReviewed)
	return res, nil
}

// forget drops a repository's fingerprint record.
//
// Used when a recorded fingerprint would describe a state that no pass ever
// produced. Deleting the entry is the only honest option: the store has no
// "partially current" representation, and inventing one would be a second
// meaning for a field every other reader treats as "indexed at this tree".
func (st *indexState) forget(repo string) error {
	key := fingerprintKey(repo)
	if _, ok := st.Repos[key]; !ok {
		return nil
	}
	delete(st.Repos, key)
	return st.save()
}

// projectPrefix is the payload prefix grepai uses for a project's points,
// measured as "<workspace>/<project>/".
func projectPrefix(projectName string) string {
	return "code/" + projectName + "/"
}

// AdoptWorktree copies an existing parent index onto a worktree.
//
// The parent is the repository named by the worktree's .git pointer, and both
// project names come from the workspace registry rather than from path
// basenames, so a copy can only land where search will look for it.
func (ix *Indexer) AdoptWorktree(worktreePath, childName string) (adoption, error) {
	parentName, registryChild, _, err := resolveProjectNames(ix.cfg, worktreePath)
	if err != nil {
		return adoption{}, err
	}
	// An explicit name still wins, so an operator can repair a registry entry
	// that is about to change; the default comes from the registry rather than
	// from the path.
	if childName == "" {
		childName = registryChild
	}
	return adoptWorktreeIndex(ix.cfg, parentName, childName, worktreePath)
}
