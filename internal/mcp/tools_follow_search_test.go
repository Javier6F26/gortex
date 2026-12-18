package mcp

import (
	"errors"
	"path"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

type fakeFollowStore struct {
	*graph.Graph

	mu        sync.Mutex
	refs      []graph.IndexedFileRef
	blobs     map[string]graph.FileBlob
	refsErr   error
	gen       string
	genErr    error
	refsCalls int
	genCalls  int
}

func newFakeFollowStore() *fakeFollowStore {
	return &fakeFollowStore{Graph: graph.New(), blobs: map[string]graph.FileBlob{}}
}

func (f *fakeFollowStore) IndexedFileBlobs() ([]graph.IndexedFileRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refsCalls++
	if f.refsErr != nil {
		return nil, f.refsErr
	}
	out := make([]graph.IndexedFileRef, len(f.refs))
	copy(out, f.refs)
	return out, nil
}

func (f *fakeFollowStore) GetFileBlobByHash(hash string) (graph.FileBlob, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.blobs[hash]
	return b, ok
}

func (f *fakeFollowStore) GetFileBlobByPath(repoPrefix, filePath string) (graph.FileBlob, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.refs {
		if r.RepoPrefix == repoPrefix && r.FilePath == filePath {
			if b, ok := f.blobs[r.ContentHash]; ok {
				return b, true
			}
		}
	}
	return graph.FileBlob{}, false
}

func (f *fakeFollowStore) StoreGeneration() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.genCalls++
	if f.genErr != nil {
		return "", f.genErr
	}
	return f.gen, nil
}

func (f *fakeFollowStore) setGeneration(gen string) {
	f.mu.Lock()
	f.gen = gen
	f.mu.Unlock()
}

func (f *fakeFollowStore) setRefsErr(err error) {
	f.mu.Lock()
	f.refsErr = err
	f.mu.Unlock()
}

func (f *fakeFollowStore) addFile(repo, rel, content, hash string, prefixedRef bool) {
	graphPath := rel
	if repo != "" {
		graphPath = repo + "/" + rel
	}
	f.Graph.AddNode(&graph.Node{
		ID: graphPath, Kind: graph.KindFile, Name: path.Base(graphPath),
		FilePath: graphPath, RepoPrefix: repo, Language: "go",
	})
	refPath := rel
	if prefixedRef {
		refPath = graphPath
	}
	f.mu.Lock()
	f.refs = append(f.refs, graph.IndexedFileRef{
		RepoPrefix: repo, FilePath: refPath, ContentHash: hash,
	})
	f.blobs[hash] = graph.FileBlob{ContentHash: hash, Body: []byte(content), Size: len(content)}
	f.mu.Unlock()
}

func (f *fakeFollowStore) addContract(repo, id string) {
	f.Graph.AddNode(&graph.Node{
		ID: id, Kind: graph.KindContract, Name: id,
		FilePath: repo + "/api.go", RepoPrefix: repo, Language: "contract",
		Meta: map[string]any{
			"type": "http", "role": "provider", "symbol_id": id,
			"line": 1, "confidence": 0.9,
		},
	})
}

func newFakeFollowerServer(t *testing.T, store graph.Store) *Server {
	t.Helper()
	eng := query.NewEngine(store)
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{Follow: true})
	require.True(t, srv.FollowMode())
	return srv
}

func matchPaths(out map[string]any) []string {
	raw, _ := out["matches"].([]any)
	paths := make([]string, 0, len(raw))
	for _, m := range raw {
		if mm, ok := m.(map[string]any); ok {
			if p, ok := mm["path"].(string); ok {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

func TestFollower_SearchText_GenerationChangeRebuilds(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "0")
	st := newFakeFollowStore()
	st.addFile("repoA", "calc.go", "package a\n\nfunc Alpha() {}\n", "hashA", true)
	st.setGeneration("gen-1")
	srv := newFakeFollowerServer(t, st)

	out := mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"}))
	require.EqualValues(t, 1, out["count"])
	require.Equal(t, []string{"repoA/calc.go"}, matchPaths(out))

	st.addFile("repoB", "beta.go", "package b\n\nfunc Beta() {}\n", "hashB", true)
	st.setGeneration("gen-2")
	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Beta"}))
	require.EqualValues(t, 1, out["count"])
	require.Equal(t, []string{"repoB/beta.go"}, matchPaths(out))

	st.mu.Lock()
	refsCalls := st.refsCalls
	st.mu.Unlock()
	require.Equal(t, 2, refsCalls, "cada cambio de generación reconstruye una sola vez")
}

func TestFollower_SearchText_UnchangedGenerationDoesNotRebuild(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "0")
	st := newFakeFollowStore()
	st.addFile("repoA", "calc.go", "package a\n\nfunc Alpha() {}\n", "hashA", true)
	st.setGeneration("gen-1")
	srv := newFakeFollowerServer(t, st)

	mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"}))
	mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"}))
	mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "package a"}))

	st.mu.Lock()
	refsCalls, genCalls := st.refsCalls, st.genCalls
	st.mu.Unlock()
	require.Equal(t, 1, refsCalls, "sin cambio de token no se reconstruye el índice")
	require.Equal(t, 3, genCalls, "con intervalo 0 se comprueba el token en cada llamada")
}

func TestFollower_SearchText_FailedBuildRetriesAndServesPrevious(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "0")
	st := newFakeFollowStore()
	st.addFile("repoA", "calc.go", "package a\n\nfunc Alpha() {}\n", "hashA", true)
	st.setGeneration("gen-1")
	srv := newFakeFollowerServer(t, st)
	mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"}))

	st.addFile("repoB", "beta.go", "package b\n\nfunc Beta() {}\n", "hashB", true)
	st.setGeneration("gen-2")
	st.setRefsErr(errors.New("pg down"))
	out := mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Beta"}))
	require.EqualValues(t, 0, out["count"], "la reconstrucción fallida deja el índice anterior")
	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"}))
	require.EqualValues(t, 1, out["count"], "el índice anterior sigue sirviendo durante el fallo")

	st.setRefsErr(nil)
	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Beta"}))
	require.EqualValues(t, 1, out["count"], "el siguiente intento reintenta la reconstrucción")
	require.Equal(t, []string{"repoB/beta.go"}, matchPaths(out))
}

func TestFollower_SearchText_InitialBuildFailureRetries(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "30")
	st := newFakeFollowStore()
	st.addFile("repoA", "calc.go", "package a\n\nfunc Alpha() {}\n", "hashA", true)
	st.setGeneration("gen-1")
	st.setRefsErr(errors.New("pg down"))
	srv := newFakeFollowerServer(t, st)

	res := call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"})
	require.True(t, res.IsError)
	st.setRefsErr(nil)
	out := mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "func Alpha"}))
	require.EqualValues(t, 1, out["count"])
}

func TestFollower_SearchText_RepoFilterAndPathPrefix(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "0")
	st := newFakeFollowStore()
	// Ambos refs llevan file_path sin prefijo de repo: el mapa no debe pisarse.
	st.addFile("repoA", "internal/same.go", "package a\n// NeedleA\n", "hashA", false)
	st.addFile("repoB", "internal/same.go", "package b\n// NeedleB\n", "hashB", false)
	st.setGeneration("gen-1")
	srv := newFakeFollowerServer(t, st)

	out := mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle"}))
	require.EqualValues(t, 2, out["count"])
	require.ElementsMatch(t, []string{"repoA/internal/same.go", "repoB/internal/same.go"}, matchPaths(out))

	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle", "repo": "repoB"}))
	require.EqualValues(t, 1, out["count"])
	require.Equal(t, []string{"repoB/internal/same.go"}, matchPaths(out))

	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle", "repo": "repoA"}))
	require.EqualValues(t, 1, out["count"])
	require.Equal(t, []string{"repoA/internal/same.go"}, matchPaths(out))

	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle", "repo": "repoA", "regexp": true}))
	require.EqualValues(t, 1, out["count"])
	require.Equal(t, []string{"repoA/internal/same.go"}, matchPaths(out))

	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle", "path": "internal/same.go"}))
	require.EqualValues(t, 2, out["count"], "path repo-relativo se expande con los prefijos de repo")

	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle", "path": "internal/same.go", "repo": "repoB"}))
	require.EqualValues(t, 1, out["count"])
	require.Equal(t, []string{"repoB/internal/same.go"}, matchPaths(out))

	out = mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "Needle", "repo": "missing"}))
	require.EqualValues(t, 0, out["count"])
	require.NotEmpty(t, out["scope_note"])

	st.mu.Lock()
	refsCalls := st.refsCalls
	st.mu.Unlock()
	require.Equal(t, 1, refsCalls, "mismo token: una sola construcción para todas las consultas")
}

func TestFollower_Contracts_GenerationChangeRebuilds(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "0")
	st := newFakeFollowStore()
	st.addContract("repoA", "http::GET::/a")
	st.setGeneration("gen-1")
	srv := newFakeFollowerServer(t, st)

	out := mustJSON(t, call(t, srv.handleContracts, map[string]any{"action": "list", "all_repos": true}))
	require.EqualValues(t, 1, out["total"])

	st.addContract("repoB", "http::GET::/b")
	st.setGeneration("gen-2")
	out = mustJSON(t, call(t, srv.handleContracts, map[string]any{"action": "list", "all_repos": true}))
	require.EqualValues(t, 2, out["total"])
}
