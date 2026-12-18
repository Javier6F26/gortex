package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// persistRepoIndexState records the per-repo freshness provenance at the
// end of a (re)index. diskTarget is the durable store when indexing
// streams to disk; nil falls back to idx.graph. Backends without durable
// state (the in-memory graph) do not implement RepoIndexStateWriter, so
// the write is skipped — exactly like the file-mtime ledger.
func (idx *Indexer) persistRepoIndexState(diskTarget graph.Store, rootAbs, workspaceFP string, nodes, edges int) {
	sha, dirty := repoHeadAndDirty(rootAbs)
	idx.persistRepoIndexStateValues(diskTarget, sha, dirty, workspaceFP, nodes, edges)
}

// persistRepoIndexStateValues writes the freshness row with an explicit
// HEAD and dirty bit. The full-index path captures those before returning
// and defers the write until after FlushBulk succeeds, so the stamped
// commit is the one the persisted graph actually reflects even when a
// newer commit lands while the drain is running.
func (idx *Indexer) persistRepoIndexStateValues(diskTarget graph.Store, sha string, dirty bool, workspaceFP string, nodes, edges int) {
	target := graph.Store(idx.graph)
	if diskTarget != nil {
		target = diskTarget
	}
	w, ok := target.(graph.RepoIndexStateWriter)
	if !ok {
		return
	}
	vers, _ := json.Marshal(extractorVersionsSnapshot())
	st := graph.RepoIndexState{
		RepoPrefix:        idx.repoPrefix,
		IndexedSHA:        sha,
		Dirty:             dirty,
		IndexedAt:         time.Now().Unix(),
		WorkspaceFP:       workspaceFP,
		NodeCount:         nodes,
		EdgeCount:         edges,
		ExtractorVersions: string(vers),
	}
	if err := w.SetRepoIndexState(st); err != nil {
		idx.logger.Warn("persist repo index state failed",
			zap.String("repo", idx.repoPrefix), zap.Error(err))
	}
}

// persistRepoIndexStateAt stamps an explicit commit SHA instead of
// re-reading the working tree's current HEAD. The git-watcher uses it so
// a reconcile that finishes while a newer commit has already advanced
// HEAD records the commit it applied, not the one ahead of the graph.
func (idx *Indexer) persistRepoIndexStateAt(diskTarget graph.Store, rootAbs, shaOverride, workspaceFP string, nodes, edges int) {
	sha, dirty := repoHeadAndDirty(rootAbs)
	if shaOverride != "" {
		// The working tree sits at a different commit than the one the
		// graph was just caught up to; report it as dirty so freshness
		// consumers do not mistake it for an exact HEAD match.
		if sha != shaOverride {
			dirty = true
		}
		sha = shaOverride
	}
	idx.persistRepoIndexStateValues(diskTarget, sha, dirty, workspaceFP, nodes, edges)
}

// reconcileRepoIndexState re-stamps the per-repo freshness row at the
// current HEAD after the git-watcher catches the index up to a new
// commit. The full (re)index is otherwise the only writer of this row,
// so without this the row keeps the SHA from the last full index and
// `gortex repos` reports the repo stale even though the in-memory graph
// already reflects HEAD. The Merkle baseline (WorkspaceFP) from that
// last full index is preserved — the incremental reconcile diffs against
// it but never rebuilds it. No-op on backends without durable index
// state (the in-memory graph is not a RepoIndexStateWriter).
func (idx *Indexer) reconcileRepoIndexState(rootAbs string) {
	prevFP := ""
	if r, ok := graph.Store(idx.graph).(graph.RepoIndexStateReader); ok {
		if prev, found, _ := r.GetRepoIndexState(idx.repoPrefix); found {
			prevFP = prev.WorkspaceFP
		}
	}
	nodes, edges := idx.repoNodeEdgeCount()
	idx.persistRepoIndexState(nil, rootAbs, prevFP, nodes, edges)
}

// reconcileRepoIndexStateAt re-stamps the freshness row at an explicit
// commit SHA, preserving the Merkle baseline from the previous row.
func (idx *Indexer) reconcileRepoIndexStateAt(rootAbs, sha string) {
	prevFP := ""
	if r, ok := graph.Store(idx.graph).(graph.RepoIndexStateReader); ok {
		if prev, found, _ := r.GetRepoIndexState(idx.repoPrefix); found {
			prevFP = prev.WorkspaceFP
		}
	}
	nodes, edges := idx.repoNodeEdgeCount()
	idx.persistRepoIndexStateAt(nil, rootAbs, sha, prevFP, nodes, edges)
}

// restampIfCaughtUp advances the freshness row from incremental catch-up
// paths (fsnotify patches, the adaptive poller, scoped reindexes) once
// every path changed between the stamped commit and HEAD is already in
// the graph. The git-watcher remains the authoritative path, but relying
// on it alone leaves the row stale whenever its ref watch is unavailable,
// slow, or seeded after the commit landed. Checking the diff against the
// recorded mtimes keeps a multi-file commit from being stamped after only
// its first file was patched.
// En español: si el diff entre el SHA sellado y HEAD ya está aplicado
// (todos los ficheros cambiados tienen su mtime al día o fueron
// eliminados), se re-sella la fila sin esperar al git-watcher; si falta
// aunque sea un fichero del commit, no se avanza para no mentir sobre el
// estado real del grafo.
func (idx *Indexer) restampIfCaughtUp(rootAbs string) {
	target := graph.Store(idx.graph)
	reader, ok := target.(graph.RepoIndexStateReader)
	if !ok {
		return
	}
	if _, ok := target.(graph.RepoIndexStateWriter); !ok {
		return
	}
	prev, found, err := reader.GetRepoIndexState(idx.repoPrefix)
	if err != nil || !found || prev.IndexedSHA == "" {
		return
	}
	if rootAbs == "" {
		rootAbs = idx.rootPath
	}
	if rootAbs == "" {
		return
	}
	curSHA := repoHead(rootAbs)
	if curSHA == "" || curSHA == prev.IndexedSHA {
		return
	}
	if !idx.headCaughtUp(rootAbs, prev.IndexedSHA, curSHA) {
		return
	}
	nodes, edges := idx.repoNodeEdgeCount()
	idx.persistRepoIndexStateAt(nil, rootAbs, curSHA, prev.WorkspaceFP, nodes, edges)
}

// headCaughtUp reports whether every path changed between oldSHA and
// newSHA is represented in the current graph state. A missing git object
// (force-push/gc) or diff error is treated conservatively as "not caught
// up" so the row is left for the git-watcher/poller to advance.
func (idx *Indexer) headCaughtUp(rootAbs, oldSHA, newSHA string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := gitcmd.Run(ctx, rootAbs, "diff", "--name-status", "-M", "-C", "-z", oldSHA, newSHA)
	if err != nil {
		if idx.logger != nil {
			idx.logger.Debug("repo index state: diff probe failed",
				zap.String("from", oldSHA), zap.String("to", newSHA), zap.Error(err))
		}
		return false
	}
	fields := bytes.Split(out, []byte{0})
	for i := 0; i < len(fields); {
		status := string(fields[i])
		i++
		if status == "" {
			continue
		}
		paths := 1
		if status[0] == 'R' || status[0] == 'C' {
			paths = 2
		}
		for n := 0; n < paths && i < len(fields); n++ {
			rel := string(fields[i])
			i++
			if rel == "" {
				continue
			}
			if !idx.pathCaughtUp(rootAbs, rel) {
				return false
			}
		}
	}
	return true
}

// pathCaughtUp reports whether one changed repo-relative path has been
// applied to the graph: a tracked file must exist with an mtime no newer
// than the recorded one, a previously tracked deletion must be evicted,
// and an indexable file that was never tracked must not be assumed fresh.
func (idx *Indexer) pathCaughtUp(rootAbs, rel string) bool {
	abs := filepath.Join(rootAbs, filepath.FromSlash(rel))
	info, statErr := os.Stat(abs)
	gone := statErr != nil
	relRel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return false
	}
	key := pathkey.Normalize(filepath.ToSlash(relRel))
	idx.mtimeMu.RLock()
	recorded, tracked := idx.fileMtimes[key]
	idx.mtimeMu.RUnlock()
	if tracked {
		if gone {
			return false
		}
		return info.ModTime().UnixNano() <= recorded
	}
	if gone || info.IsDir() {
		return true
	}
	if _, ok := idx.effectiveLanguage(abs, nil); !ok {
		return true
	}
	return idx.shouldExclude(abs, rootAbs, false)
}

// repoHeadAndDirty returns the working tree's current commit SHA and
// whether it has uncommitted changes. Best-effort: a non-git directory or
// any git error yields ("", false) — freshness provenance never blocks
// indexing. Git shell-outs route through the shared concurrency limiter.
func repoHeadAndDirty(rootAbs string) (sha string, dirty bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sha, err := gitcmd.Output(ctx, rootAbs, "rev-parse", "HEAD")
	if err != nil {
		return "", false
	}
	status, err := gitcmd.Output(ctx, rootAbs, "status", "--porcelain")
	if err != nil {
		return sha, false
	}
	return sha, status != ""
}

// repoHead returns the working tree's current commit SHA, or "" for a non-git
// directory or any git error. A lighter probe than repoHeadAndDirty when the
// caller does not yet need the dirty bit — it skips the git status shell-out,
// which is the slow half on a large repo. The dirty bit is fetched separately
// (via repoHeadAndDirty) only when the cheap sha check leaves the decision open.
func repoHead(rootAbs string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sha, err := gitcmd.Output(ctx, rootAbs, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return sha
}
