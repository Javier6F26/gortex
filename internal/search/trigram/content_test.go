package trigram

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

type memContent map[string]string

func (m memContent) ReadContent(hash string) ([]byte, bool) {
	b, ok := m[hash]
	return []byte(b), ok
}

func (m memContent) StreamContent(hashes []string, fn func(string, []byte)) error {
	for _, h := range hashes {
		if b, ok := m[h]; ok {
			fn(h, []byte(b))
		}
	}
	return nil
}

func TestContentSearcher_MatchesPathSearcher(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	words := []string{"alpha", "beta", "gamma", "delta", "Alpha", "ñandú", "x", "func", "return"}
	content := memContent{}
	byPath := mapSource{}
	var paths []string
	var refs []ContentRef
	for i := range 60 {
		body := ""
		for range rng.Intn(20) {
			body += words[rng.Intn(len(words))] + " " + words[rng.Intn(len(words))] + "\n"
		}
		hash := fmt.Sprintf("h%d", i)
		content[hash] = body
		for branch := range 1 + rng.Intn(3) {
			p := fmt.Sprintf("repo-%d/f%02d.go", branch, i)
			byPath[p] = []byte(body)
			paths = append(paths, p)
			refs = append(refs, ContentRef{Path: p, Hash: hash})
		}
	}
	slices.Sort(paths)
	want := BuildFromSource(byPath, paths)
	got := NewContentSearcher(content)
	if err := got.Refresh(refs); err != nil {
		t.Fatal(err)
	}

	for _, limit := range []int{0, 1, 7, 1000} {
		for _, q := range []string{"alpha", "alpha beta", "ñandú", "x", "al", "absent"} {
			if w, g := want.Grep(q, limit), got.Grep(context.Background(), q, limit); !reflect.DeepEqual(w, g) {
				t.Errorf("Grep(%q, %d) = %v, want %v", q, limit, g, w)
			}
		}
		for pat, lits := range map[string][]string{`(?i)alpha`: nil, `func \w+`: {"func"}, `gamma.*delta`: {"gamma", "delta"}} {
			re := regexp.MustCompile(pat)
			if w, g := want.GrepRegexp(re, lits, "", limit), got.GrepRegexp(context.Background(), re, lits, limit); !reflect.DeepEqual(w, g) {
				t.Errorf("GrepRegexp(%q, %d) = %v, want %v", pat, limit, g, w)
			}
		}
	}
}

func TestContentSearcher_RefreshFollowsTheFileSet(t *testing.T) {
	content := memContent{"h1": "old text\n", "h2": "new text\n"}
	s := NewContentSearcher(content)
	grep := func(q string) int { return len(s.Grep(context.Background(), q, 0)) }
	for _, step := range []struct {
		hash     string
		old, new int
	}{{"h1", 1, 0}, {"h2", 0, 1}, {"h1", 1, 0}} {
		if err := s.Refresh([]ContentRef{{Path: "a.go", Hash: step.hash}}); err != nil {
			t.Fatal(err)
		}
		if o, n := grep("old"), grep("new"); o != step.old || n != step.new {
			t.Errorf("after %s: old=%d new=%d, want %d %d", step.hash, o, n, step.old, step.new)
		}
	}
	for i := range 50 {
		h := fmt.Sprintf("v%d", i)
		content[h] = fmt.Sprintf("version %d\n", i)
		if err := s.Refresh([]ContentRef{{Path: "a.go", Hash: h}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.docOf) > 3 {
		t.Errorf("%d documents kept for one path", len(s.docOf))
	}
	if grep("version 49") != 1 || grep("version 48") != 0 {
		t.Error("search does not follow the last refresh")
	}
}

func TestContentSearcher_SkipsBinaryContent(t *testing.T) {
	content := memContent{"bin": "needle\x00\x01", "txt": "needle\n"}
	s := NewContentSearcher(content)
	if err := s.Refresh([]ContentRef{{Path: "a.png", Hash: "bin"}, {Path: "a.go", Hash: "txt"}}); err != nil {
		t.Fatal(err)
	}
	want := []Match{{Path: "a.go", Line: 1, Text: "needle"}}
	if got := s.Grep(context.Background(), "needle", 0); !reflect.DeepEqual(got, want) {
		t.Errorf("Grep = %v, want %v", got, want)
	}
	if got := s.GrepRegexp(context.Background(), regexp.MustCompile("n.*"), nil, 0); !reflect.DeepEqual(got, want) {
		t.Errorf("GrepRegexp = %v, want %v", got, want)
	}
}

func TestContentSearcher_ClipsVeryLongLines(t *testing.T) {
	line := strings.Repeat("a", 5000) + "needle" + strings.Repeat("ñ", 5000)
	s := NewContentSearcher(memContent{"h": line})
	if err := s.Refresh([]ContentRef{{Path: "min.js", Hash: "h"}}); err != nil {
		t.Fatal(err)
	}
	got := s.Grep(context.Background(), "needle", 0)
	if len(got) != 1 || len(got[0].Text) > maxLineText ||
		!strings.Contains(got[0].Text, "needle") || !strings.Contains(line, got[0].Text) {
		t.Errorf("Grep = %v", got)
	}
}

// Clipping must not drop the bytes of a line in a legacy encoding: they are part
// of the text, and a short line reports them untouched.
func TestContentSearcher_ClipKeepsInvalidBytesInsideTheWindow(t *testing.T) {
	line := strings.Repeat("ñ", 500) + "caf\xe9 needle" + strings.Repeat("ñ", 500)
	s := NewContentSearcher(memContent{"h": line})
	if err := s.Refresh([]ContentRef{{Path: "min.js", Hash: "h"}}); err != nil {
		t.Fatal(err)
	}
	got := s.Grep(context.Background(), "needle", 0)
	if len(got) != 1 || !strings.Contains(got[0].Text, "caf\xe9 needle") {
		t.Fatalf("Grep = %v", got)
	}
	if text := strings.Replace(got[0].Text, "\xe9", "", 1); strings.ToValidUTF8(text, "?") != text {
		t.Errorf("the window splits a rune: %q", got[0].Text)
	}
}

// failingContent fails after delivering the first n bodies of a stream.
type failingContent struct {
	memContent
	n int
}

func (f *failingContent) StreamContent(hashes []string, fn func(string, []byte)) error {
	if f.n < 0 {
		return f.memContent.StreamContent(hashes, fn)
	}
	_ = f.memContent.StreamContent(hashes[:min(f.n, len(hashes))], fn)
	return errors.New("connection lost")
}

func TestContentSearcher_FailedRefreshKeepsThePreviousSet(t *testing.T) {
	src := &failingContent{memContent: memContent{"a": "needle a\n", "b": "needle b\n", "c": "needle c\n"}, n: -1}
	s := NewContentSearcher(src)
	if err := s.Refresh([]ContentRef{{Path: "a.go", Hash: "a"}}); err != nil {
		t.Fatal(err)
	}
	next := []ContentRef{{Path: "b.go", Hash: "b"}, {Path: "c.go", Hash: "c"}}
	paths := func() (out []string) {
		for _, m := range s.Grep(context.Background(), "needle", 0) {
			out = append(out, m.Path)
		}
		return out
	}
	src.n = 1
	if err := s.Refresh(next); err == nil {
		t.Fatal("Refresh hid the read error")
	}
	if got := paths(); !slices.Equal(got, []string{"a.go"}) {
		t.Errorf("after a failed refresh: %v", got)
	}
	src.n = -1
	if err := s.Refresh(next); err != nil {
		t.Fatal(err)
	}
	if got := paths(); !slices.Equal(got, []string{"b.go", "c.go"}) {
		t.Errorf("after the retry: %v", got)
	}
}

func TestContentSearcher_MissingContentIsRetried(t *testing.T) {
	content := memContent{"a": "needle\n"}
	s := NewContentSearcher(content)
	refs := []ContentRef{{Path: "a.go", Hash: "a"}, {Path: "b.go", Hash: "b"}}
	for want := 1; want <= 2; want++ {
		if err := s.Refresh(refs); err != nil {
			t.Fatal(err)
		}
		if got := s.Grep(context.Background(), "needle", 0); len(got) != want {
			t.Errorf("Grep = %v, want %d matches", got, want)
		}
		content["b"] = "needle\n"
	}
}

// Every search must see one consistent file set while refreshes, including the
// ones that rebuild the index, run beside it. Meant for the race detector.
func TestContentSearcher_SearchesDuringRefresh(t *testing.T) {
	content := memContent{}
	generation := func(g int) (refs []ContentRef) {
		for i := range 20 {
			refs = append(refs, ContentRef{Path: fmt.Sprintf("f%02d.go", i), Hash: fmt.Sprintf("g%d-%d", g, i)})
		}
		return refs
	}
	for g := range 30 {
		for i, r := range generation(g) {
			content[r.Hash] = fmt.Sprintf("needle gen%d file%d\n", g, i)
		}
	}
	s := NewContentSearcher(content)
	if err := s.Refresh(generation(0)); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				got := s.Grep(context.Background(), "needle", 0)
				if len(got) != 20 {
					t.Errorf("%d matches, want 20", len(got))
					return
				}
				gen := strings.Fields(got[0].Text)[1]
				for _, m := range got {
					if !strings.Contains(m.Text, gen+" ") {
						t.Errorf("mixed generations: %q and %q", got[0].Text, m.Text)
						return
					}
				}
			}
		})
	}
	for g := 1; g < 30; g++ {
		if err := s.Refresh(generation(g)); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
}
