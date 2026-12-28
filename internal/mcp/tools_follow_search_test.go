package mcp

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// blobGraph is an in-memory graph that also serves file blobs.
type blobGraph struct {
	*graph.Graph
	bodies    map[string]string
	list      func() error
	streamErr error
	read      func()
}

func (b *blobGraph) IndexedFileBlobs() ([]graph.IndexedFileRef, error) {
	if b.list != nil {
		if err := b.list(); err != nil {
			return nil, err
		}
	}
	var refs []graph.IndexedFileRef
	for hash := range b.bodies {
		refs = append(refs, graph.IndexedFileRef{FilePath: hash + ".go", ContentHash: hash})
	}
	return refs, nil
}

func (b *blobGraph) GetFileBlobByPath(string, string) (graph.FileBlob, bool) {
	return graph.FileBlob{}, false
}

func (b *blobGraph) GetFileBlobByHash(hash string) (graph.FileBlob, bool) {
	if b.read != nil {
		b.read()
	}
	body, ok := b.bodies[hash]
	return graph.FileBlob{ContentHash: hash, Body: []byte(body), Size: len(body)}, ok
}

func (b *blobGraph) StreamFileBlobs(hashes []string, fn func(string, []byte)) error {
	for _, h := range hashes {
		if body, ok := b.bodies[h]; ok {
			fn(h, []byte(body))
		}
	}
	return b.streamErr
}

func newBlobFollower(t *testing.T, g graph.Store) *Server {
	t.Helper()
	return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{Follow: true})
}

// A search cut short by its context must not pass off what it found so far as
// the complete answer.
func TestFollowerSearchText_CancelledSearchIsAnError(t *testing.T) {
	g := &blobGraph{Graph: graph.New(), bodies: map[string]string{}}
	for i := range 5 {
		g.bodies[fmt.Sprintf("h%d", i)] = "needle\n"
	}
	srv := newBlobFollower(t, g)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.read = cancel

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "needle"}
	res, err := srv.handleSearchText(ctx, req)
	require.NoError(t, err)
	require.True(t, res.IsError, "partial result: %+v", res.Content)
}

// A read error while building is reported as transient, and the next call
// builds the index again.
func TestFollowerSearchText_FailedBuildIsReportedAndRetried(t *testing.T) {
	g := &blobGraph{Graph: graph.New(), bodies: map[string]string{"h1": "needle\n", "h2": "needle\n"}}
	srv := newBlobFollower(t, g)
	args := map[string]any{"query": "needle"}

	g.streamErr = errors.New("connection lost")
	res := call(t, srv.handleSearchText, args)
	require.True(t, res.IsError)
	require.NotContains(t, toolText(res), "no file blobs")

	g.streamErr = nil
	g.list = func() error { return errors.New("connection lost") }
	res = call(t, srv.handleSearchText, args)
	require.True(t, res.IsError)
	require.NotContains(t, toolText(res), "no file blobs")

	g.list = nil
	require.EqualValues(t, 2, mustJSON(t, call(t, srv.handleSearchText, args))["count"])
}

// An empty store and a store without blobs keep the typed error, and an empty
// store is searchable as soon as the writer publishes.
func TestFollowerSearchText_NoBlobs(t *testing.T) {
	args := map[string]any{"query": "needle"}
	res := call(t, newBlobFollower(t, graph.New()).handleSearchText, args)
	require.True(t, res.IsError)
	require.Contains(t, toolText(res), "follow_no_disk")

	g := &blobGraph{Graph: graph.New(), bodies: map[string]string{}}
	srv := newBlobFollower(t, g)
	res = call(t, srv.handleSearchText, args)
	require.True(t, res.IsError)
	require.Contains(t, toolText(res), "follow_no_disk")
	g.bodies["h1"] = "needle\n"
	require.EqualValues(t, 1, mustJSON(t, call(t, srv.handleSearchText, args))["count"])
}

// While a slow refresh runs, other searches answer from the current file set,
// even when another refresh interval goes by.
func TestFollowerSearchText_SlowRefreshBlocksNobodyElse(t *testing.T) {
	g := &blobGraph{Graph: graph.New(), bodies: map[string]string{"h1": "needle\n"}}
	srv := newBlobFollower(t, g)
	search := func() any {
		return mustJSON(t, call(t, srv.handleSearchText, map[string]any{"query": "needle"}))["count"]
	}
	require.EqualValues(t, 1, search())

	expire := func() {
		srv.followSearcherMu.Lock()
		srv.followSearcherAt = time.Now().Add(-2 * followSearchRefreshInterval)
		srv.followSearcherMu.Unlock()
	}
	entered, release := make(chan struct{}, 2), make(chan struct{})
	g.list = func() error {
		entered <- struct{}{}
		<-release
		return nil
	}
	expire()
	slow, other := make(chan any, 1), make(chan any, 1)
	go func() { slow <- search() }()
	<-entered
	expire()
	go func() { other <- search() }()
	select {
	case n := <-other:
		require.EqualValues(t, 1, n)
	case <-time.After(5 * time.Second):
		t.Error("a second search waited for the running refresh")
	}
	close(release)
	require.EqualValues(t, 1, <-slow)
}

// plainStore hides the optional capabilities of the graph it wraps.
type plainStore struct{ graph.Store }

// The enclosing symbols are the same with and without NodesInFilesByKind.
func TestEnclosingSymbols_FallbackMatchesFinder(t *testing.T) {
	g := graph.New()
	for _, n := range []*graph.Node{
		{ID: "a.go::T", Kind: graph.KindType, Name: "T", FilePath: "a.go", StartLine: 1, EndLine: 9},
		{ID: "a.go::T.M", Kind: graph.KindMethod, Name: "M", FilePath: "a.go", StartLine: 3, EndLine: 5},
		{ID: "a.go::v", Kind: graph.KindVariable, Name: "v", FilePath: "a.go", StartLine: 4, EndLine: 4},
		{ID: "b.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "b.go", StartLine: 1, EndLine: 9},
	} {
		g.AddNode(n)
	}
	var plain graph.Store = plainStore{g}
	_, hasFinder := plain.(graph.NodesInFilesByKindFinder)
	require.False(t, hasFinder)
	for _, st := range []graph.Store{g, plain} {
		idx := newBlobFollower(t, st).buildFileSymbolIndexForPaths(map[string]struct{}{"a.go": {}})
		require.Len(t, idx, 1)
		for line, want := range map[int]string{2: "a.go::T", 4: "a.go::T.M", 10: ""} {
			id, _ := idx["a.go"].find(line)
			require.Equal(t, want, id, "line %d", line)
		}
	}
}
