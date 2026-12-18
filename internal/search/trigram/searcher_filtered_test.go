package trigram

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestGrepFiltered_AppliesPredicateBeforeLimit(t *testing.T) {
	src := mapSource{
		"a/a.go": []byte("needle\nneedle\nneedle\n"),
		"b/b.go": []byte("needle\n"),
	}
	s := BuildFromSource(src, []string{"a/a.go", "b/b.go"})

	got := s.GrepFiltered("needle", func(p string) bool { return strings.HasPrefix(p, "b/") }, 1)
	if len(got) != 1 || got[0].Path != "b/b.go" {
		t.Fatalf("filtered grep must not let excluded files consume the limit: %+v", got)
	}

	got = s.GrepFiltered("needle", func(p string) bool { return strings.HasPrefix(p, "a/") }, 2)
	if len(got) != 2 {
		t.Fatalf("filtered grep should cap at limit within allowed files: %+v", got)
	}
}

func TestGrepRegexpFiltered_AppliesPredicateBeforeLimit(t *testing.T) {
	src := mapSource{
		"a/a.go": []byte("needleA\nneedleA\n"),
		"b/b.go": []byte("needleB\n"),
	}
	s := BuildFromSource(src, []string{"a/a.go", "b/b.go"})
	re := regexp.MustCompile(`needle[A-Z]`)

	got := s.GrepRegexpFiltered(re, []string{"needle"}, "", func(p string) bool { return p == "b/b.go" }, 1)
	if len(got) != 1 || got[0].Path != "b/b.go" {
		t.Fatalf("filtered regexp grep must return the allowed match: %+v", got)
	}

	plain := s.GrepRegexp(re, []string{"needle"}, "", 0)
	filtered := s.GrepRegexpFiltered(re, []string{"needle"}, "", nil, 0)
	if !reflect.DeepEqual(plain, filtered) {
		t.Fatalf("nil predicate must match plain GrepRegexp: %+v != %+v", plain, filtered)
	}
}
