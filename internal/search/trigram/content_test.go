package trigram

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"slices"
	"strings"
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
