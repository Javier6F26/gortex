package trigram

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// ContentRef names one searchable path and the hash of its bytes.
type ContentRef struct {
	Path string
	Hash string
}

// ContentSource reads content-addressed bytes.
type ContentSource interface {
	// ReadContent returns the bytes stored under hash.
	ReadContent(hash string) ([]byte, bool)
	// StreamContent calls fn once per stored hash, in any order. body is only
	// valid during the call.
	StreamContent(hashes []string, fn func(hash string, body []byte)) error
}

// ContentSearcher is the content-addressed counterpart of Searcher. A document
// is a distinct content hash, not a path, so identical files (the same file in
// several branches of a repo) are indexed and scanned once. Postings are
// delta-varint encoded and there is no per-document trigram list, because
// documents are never removed one by one: a hash no path refers to any more is
// skipped at query time and dropped by the next full rebuild.
//
// Content with a NUL byte is binary and not searchable, as in grep: compressed
// bytes hold nearly every one of the 16.7M possible trigrams, so a few images
// would otherwise cost more memory than all the source text.
type ContentSearcher struct {
	src ContentSource

	refreshMu sync.Mutex

	mu    sync.RWMutex
	post  map[trigram]posting
	docOf map[string]uint32
	// binary holds the hashes known to be unsearchable.
	binary map[string]struct{}
	paths  []pathDoc
}

type pathDoc struct {
	path string
	hash string
	doc  uint32
}

type posting struct {
	last uint32
	buf  []byte
}

type lineHit struct {
	line int
	text string
}

// Lines longer than maxLineText are reported as a window around the match.
// Minified files have lines of hundreds of KiB, and a few of them would use up
// the caller's whole response budget.
const (
	maxLineText   = 300
	lineTextAhead = 100
)

func clipLine(text string, at int) string {
	if len(text) <= maxLineText {
		return text
	}
	start := max(0, min(at-lineTextAhead, len(text)-maxLineText))
	end := start + maxLineText
	// Move both cuts to a rune boundary. A rune has at most three continuation
	// bytes; more than that is not UTF-8, and the cut stays near where it was.
	for i := 0; i < utf8.UTFMax-1 && start > 0 && !utf8.RuneStart(text[start]); i++ {
		start++
	}
	for i := 0; i < utf8.UTFMax-1 && end < len(text) && !utf8.RuneStart(text[end]); i++ {
		end--
	}
	return strings.Clone(text[start:end])
}

// NewContentSearcher returns an empty searcher; call Refresh to fill it.
func NewContentSearcher(src ContentSource) *ContentSearcher {
	return &ContentSearcher{src: src, post: map[trigram]posting{}, docOf: map[string]uint32{}, binary: map[string]struct{}{}}
}

// Refresh makes refs the searchable set, reading only content not yet indexed.
// Searches keep running against the previous set meanwhile.
func (s *ContentSearcher) Refresh(refs []ContentRef) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	live := make(map[string]struct{}, len(refs))
	var missing []string
	s.mu.RLock()
	indexed := len(s.docOf) + len(s.binary)
	for _, r := range refs {
		if _, seen := live[r.Hash]; seen {
			continue
		}
		live[r.Hash] = struct{}{}
		_, text := s.docOf[r.Hash]
		_, binary := s.binary[r.Hash]
		if !text && !binary {
			missing = append(missing, r.Hash)
		}
	}
	s.mu.RUnlock()

	next := s
	if dead := indexed + len(missing) - len(live); dead > len(live) {
		next = NewContentSearcher(s.src)
		missing = missing[:0]
		for h := range live {
			missing = append(missing, h)
		}
	}
	set := newTrigramSet()
	err := s.src.StreamContent(missing, func(hash string, body []byte) {
		if bytes.IndexByte(body, 0) >= 0 {
			next.mu.Lock()
			next.binary[hash] = struct{}{}
			next.mu.Unlock()
			return
		}
		tgs := set.of(body)
		next.mu.Lock()
		next.add(hash, tgs)
		next.mu.Unlock()
	})
	if err != nil {
		return err
	}

	paths := make([]pathDoc, 0, len(refs))
	s.mu.Lock()
	defer s.mu.Unlock()
	if next != s {
		s.post, s.docOf, s.binary = next.post, next.docOf, next.binary
	}
	for _, r := range refs {
		if doc, ok := s.docOf[r.Hash]; ok {
			paths = append(paths, pathDoc{path: r.Path, hash: r.Hash, doc: doc})
		}
	}
	slices.SortFunc(paths, func(a, b pathDoc) int { return strings.Compare(a.path, b.path) })
	s.paths = paths
	return nil
}

func (s *ContentSearcher) add(hash string, tgs []trigram) {
	if _, ok := s.docOf[hash]; ok {
		return
	}
	doc := uint32(len(s.docOf))
	s.docOf[hash] = doc
	for _, tg := range tgs {
		p := s.post[tg]
		p.buf = binary.AppendUvarint(p.buf, uint64(doc-p.last))
		p.last = doc
		s.post[tg] = p
	}
}

// Grep returns up to limit lines that contain query, ordered by path and line.
// A non-positive limit returns every match.
func (s *ContentSearcher) Grep(ctx context.Context, query string, limit int) []Match {
	if query == "" {
		return nil
	}
	return s.scan(ctx, []string{query}, limit, func(line string) int {
		return strings.Index(line, query)
	})
}

// GrepRegexp is Grep for a compiled regexp. Every matching file must contain
// each of requiredLiterals; with none, every file is scanned.
func (s *ContentSearcher) GrepRegexp(ctx context.Context, re *regexp.Regexp, requiredLiterals []string, limit int) []Match {
	if re == nil {
		return nil
	}
	return s.scan(ctx, requiredLiterals, limit, func(line string) int {
		if loc := re.FindStringIndex(line); loc != nil {
			return loc[0]
		}
		return -1
	})
}

func (s *ContentSearcher) scan(ctx context.Context, literals []string, limit int, find func(string) int) []Match {
	s.mu.RLock()
	paths := s.paths
	candidate := s.candidates(literals)
	s.mu.RUnlock()

	var matches []Match
	scanned := make(map[uint32][]lineHit)
	for _, p := range paths {
		if candidate != nil && !candidate(p.doc) {
			continue
		}
		hits, ok := scanned[p.doc]
		if !ok {
			if ctx.Err() != nil {
				return matches
			}
			if body, found := s.src.ReadContent(p.hash); found {
				hits = scanLines(body, limit, find)
			}
			scanned[p.doc] = hits
		}
		for _, h := range hits {
			matches = append(matches, Match{Path: p.path, Line: h.line, Text: h.text})
			if limit > 0 && len(matches) >= limit {
				return matches
			}
		}
	}
	return matches
}

func scanLines(body []byte, limit int, find func(string) int) []lineHit {
	var hits []lineHit
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for line := 1; scanner.Scan(); line++ {
		text := scanner.Text()
		if at := find(text); at >= 0 {
			hits = append(hits, lineHit{line: line, text: clipLine(text, at)})
			if limit > 0 && len(hits) >= limit {
				break
			}
		}
	}
	return hits
}

// candidates returns a filter over documents, or nil when no literal is long
// enough to narrow them. The caller holds s.mu.
func (s *ContentSearcher) candidates(literals []string) func(uint32) bool {
	want := map[trigram]struct{}{}
	for _, lit := range literals {
		for _, tg := range trigrams([]byte(lit)) {
			want[tg] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil
	}
	hits := make([]uint32, len(s.docOf))
	for tg := range want {
		doc := uint32(0)
		for buf := s.post[tg].buf; len(buf) > 0; {
			delta, n := binary.Uvarint(buf)
			buf = buf[n:]
			doc += uint32(delta)
			hits[doc]++
		}
	}
	need := uint32(len(want))
	return func(doc uint32) bool { return int(doc) < len(hits) && hits[doc] == need }
}

// DocCount returns the number of searchable paths.
func (s *ContentSearcher) DocCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.paths)
}

// trigramSet collects distinct trigrams in a reusable 2 MiB bitmap, so indexing
// a file leaves no garbage behind.
type trigramSet struct {
	bits []uint64
	out  []trigram
}

func newTrigramSet() *trigramSet { return &trigramSet{bits: make([]uint64, 1<<18)} }

func (t *trigramSet) of(content []byte) []trigram {
	t.out = t.out[:0]
	for i := 0; i+2 < len(content); i++ {
		tg := trigram(content[i])<<16 | trigram(content[i+1])<<8 | trigram(content[i+2])
		if t.bits[tg>>6]&(1<<(tg&63)) == 0 {
			t.bits[tg>>6] |= 1 << (tg & 63)
			t.out = append(t.out, tg)
		}
	}
	for _, tg := range t.out {
		t.bits[tg>>6] = 0
	}
	return t.out
}
