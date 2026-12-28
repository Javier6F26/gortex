package mcp

import (
	"errors"
	"os"
	"regexp/syntax"
	"time"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/trigram"
)

// extractRegexLiterals returns the mandatory literal substrings (>= 3 bytes)
// a regexp must contain on every match, used to trigram-pre-filter the
// candidate file set. Mirrors the indexer's extractor (internal/indexer/
// grep.go) so a follower's regex search narrows files the same way. A pattern
// that does not parse yields no literals — safe: the scan falls back to every
// file and the compiled regexp still verifies each line.
func extractRegexLiterals(pattern string) []string {
	reSyn, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	var out []string
	var walk func(re *syntax.Regexp)
	walk = func(re *syntax.Regexp) {
		switch re.Op {
		case syntax.OpLiteral:
			if s := string(re.Rune); len(s) >= 3 {
				out = append(out, s)
			}
		case syntax.OpConcat, syntax.OpCapture, syntax.OpPlus:
			for _, sub := range re.Sub {
				walk(sub)
			}
		}
	}
	walk(reSyn)
	return out
}

// errNoFollowBlobs means the store holds nothing a follower can search: the
// backend can't serve blobs (pre-blob schema, non-PG store) or has no indexed
// files. Any other error is a failed read, worth retrying.
var errNoFollowBlobs = errors.New("no file blobs in the store")

// followBlobHashes enumerates the follower's servable file set once, returning
// a graph-path → content-hash map and the store's blob reader.
func (s *Server) followBlobHashes() (map[string]string, graph.FileBlobReader, error) {
	lister, ok := s.graph.(graph.IndexedFileBlobLister)
	if !ok {
		return nil, nil, errNoFollowBlobs
	}
	reader, ok := s.graph.(graph.FileBlobReader)
	if !ok {
		return nil, nil, errNoFollowBlobs
	}
	refs, err := lister.IndexedFileBlobs()
	if err != nil {
		return nil, nil, err
	}
	hashes := make(map[string]string, len(refs))
	for _, r := range refs {
		if r.FilePath == "" || r.ContentHash == "" {
			continue
		}
		if _, seen := hashes[r.FilePath]; !seen {
			hashes[r.FilePath] = r.ContentHash
		}
	}
	if len(hashes) == 0 {
		return nil, nil, errNoFollowBlobs
	}
	return hashes, reader, nil
}

// followSearchRefreshInterval bounds how often a search re-reads the indexed
// file list to pick up what the writer published.
const followSearchRefreshInterval = time.Minute

// blobContentSource adapts the store's file_blobs to trigram.ContentSource.
type blobContentSource struct {
	graph.FileBlobReader
	streamer graph.FileBlobStreamer
}

func (b blobContentSource) ReadContent(hash string) ([]byte, bool) {
	blob, ok := b.GetFileBlobByHash(hash)
	return blob.Body, ok
}

func (b blobContentSource) StreamContent(hashes []string, fn func(string, []byte)) error {
	return b.streamer.StreamFileBlobs(hashes, fn)
}

// followContentSearcher returns the follower's blob-backed searcher, building
// it on the first call and refreshing it with the writer's changes at most once
// per followSearchRefreshInterval. Only the first build blocks callers; during a
// refresh the others keep the previous file set, and so does everybody after a
// failed one. A failed build is not kept, so the next call tries again.
func (s *Server) followContentSearcher() (*trigram.ContentSearcher, error) {
	s.followSearcherMu.Lock()
	searcher := s.followSearcher
	if searcher == nil {
		defer s.followSearcherMu.Unlock()
		return s.buildFollowSearcher()
	}
	refresh := !s.followSearcherRefreshing && time.Since(s.followSearcherAt) >= followSearchRefreshInterval
	if refresh {
		s.followSearcherRefreshing = true
	}
	s.followSearcherMu.Unlock()
	if !refresh {
		return searcher, nil
	}

	defer func() {
		s.followSearcherMu.Lock()
		s.followSearcherAt, s.followSearcherRefreshing = time.Now(), false
		s.followSearcherMu.Unlock()
	}()
	if refs, err := s.followContentRefs(); err == nil {
		_ = searcher.Refresh(refs) // the store logs its own read failures
	}
	return searcher, nil
}

// buildFollowSearcher builds and keeps the searcher. The caller holds
// followSearcherMu.
func (s *Server) buildFollowSearcher() (*trigram.ContentSearcher, error) {
	reader, okReader := s.graph.(graph.FileBlobReader)
	streamer, okStreamer := s.graph.(graph.FileBlobStreamer)
	if !okReader || !okStreamer {
		return nil, errNoFollowBlobs
	}
	refs, err := s.followContentRefs()
	if err != nil {
		return nil, err
	}
	searcher := trigram.NewContentSearcher(blobContentSource{reader, streamer})
	if err := searcher.Refresh(refs); err != nil {
		return nil, err
	}
	s.followSearcher, s.followSearcherAt = searcher, time.Now()
	return searcher, nil
}

func (s *Server) followContentRefs() ([]trigram.ContentRef, error) {
	hashes, _, err := s.followBlobHashes()
	if err != nil {
		return nil, err
	}
	refs := make([]trigram.ContentRef, 0, len(hashes))
	for path, hash := range hashes {
		refs = append(refs, trigram.ContentRef{Path: path, Hash: hash})
	}
	return refs, nil
}

// followASTSource returns an astquery.Source that reads a target's bytes from
// the store's file_blobs by graph path — the FileSource seam that lets
// search_ast parse diskless on a follower. Returns nil when no blobs are
// servable, so the caller can fall through to a typed error.
func (s *Server) followASTSource() func(astquery.Target) ([]byte, error) {
	hashes, reader, err := s.followBlobHashes()
	if err != nil {
		return nil
	}
	return func(t astquery.Target) ([]byte, error) {
		hash, ok := hashes[t.GraphPath]
		if !ok {
			return nil, os.ErrNotExist
		}
		blob, found := reader.GetFileBlobByHash(hash)
		if !found {
			return nil, os.ErrNotExist
		}
		return blob.Body, nil
	}
}
