package mcp

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFollowCache_UnchangedTokenDoesNotRebuild(t *testing.T) {
	var token string = "gen-1"
	var builds atomic.Int32
	var tokens atomic.Int32
	var c followCache[string]

	got := c.get(
		func() (string, error) { tokens.Add(1); return token, nil },
		func() (string, error) { builds.Add(1); return "v1", nil },
		0,
	)
	require.Equal(t, "v1", got)
	got = c.get(
		func() (string, error) { tokens.Add(1); return token, nil },
		func() (string, error) { builds.Add(1); return "v1-again", nil },
		0,
	)
	require.Equal(t, "v1", got)
	require.EqualValues(t, 1, builds.Load())
	require.EqualValues(t, 2, tokens.Load(), "interval 0 must re-read the token on each call")
}

func TestFollowCache_TokenChangeRebuilds(t *testing.T) {
	var token string = "gen-1"
	var builds atomic.Int32
	var c followCache[string]
	build := func() (string, error) {
		builds.Add(1)
		return "v" + token, nil
	}
	tokenFn := func() (string, error) { return token, nil }

	require.Equal(t, "vgen-1", c.get(tokenFn, build, 0))
	token = "gen-2"
	require.Equal(t, "vgen-2", c.get(tokenFn, build, 0))
	require.EqualValues(t, 2, builds.Load())
}

func TestFollowCache_IntervalThrottlesTokenChecks(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var token string = "gen-1"
	var builds, tokens atomic.Int32
	c := followCache[string]{nowFn: func() time.Time { return now }}
	tokenFn := func() (string, error) { tokens.Add(1); return token, nil }
	build := func() (string, error) { builds.Add(1); return "v" + token, nil }

	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second))
	require.EqualValues(t, 1, tokens.Load())
	require.EqualValues(t, 1, builds.Load())

	token = "gen-2"
	now = now.Add(29 * time.Second)
	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second))
	require.EqualValues(t, 1, tokens.Load(), "within the interval the token must not be queried")
	require.EqualValues(t, 1, builds.Load())

	now = now.Add(2 * time.Second)
	require.Equal(t, "vgen-2", c.get(tokenFn, build, 30*time.Second))
	require.EqualValues(t, 2, tokens.Load())
	require.EqualValues(t, 2, builds.Load())
}

func TestFollowCache_FailedBuildRetriesImmediately(t *testing.T) {
	var token string = "gen-1"
	var builds atomic.Int32
	c := followCache[string]{}
	tokenFn := func() (string, error) { return token, nil }
	fail := true
	build := func() (string, error) {
		builds.Add(1)
		if fail {
			return "", errors.New("boom")
		}
		return "v" + token, nil
	}

	require.Equal(t, "", c.get(tokenFn, build, 30*time.Second))
	require.EqualValues(t, 1, builds.Load())
	fail = false
	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second),
		"a failed build must not be marked done: the next attempt retries immediately")
	require.EqualValues(t, 2, builds.Load())
}

func TestFollowCache_FailedRefreshKeepsOldAndRetries(t *testing.T) {
	var token string = "gen-1"
	var builds atomic.Int32
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := followCache[string]{}
	c.nowFn = func() time.Time { return now }
	tokenFn := func() (string, error) { return token, nil }
	fail := false
	build := func() (string, error) {
		builds.Add(1)
		if fail {
			return "", errors.New("boom")
		}
		return "v" + token, nil
	}

	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second))
	now = now.Add(31 * time.Second)
	token = "gen-2"
	fail = true
	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second),
		"a failed rebuild must keep serving the previous snapshot")
	fail = false
	require.Equal(t, "vgen-2", c.get(tokenFn, build, 30*time.Second),
		"after a failed rebuild the next call must retry without waiting the interval")
	require.EqualValues(t, 3, builds.Load())
}

func TestFollowCache_TokenErrorServesOldAndRetries(t *testing.T) {
	var token string = "gen-1"
	var tokenErr error
	var builds atomic.Int32
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := followCache[string]{}
	c.nowFn = func() time.Time { return now }
	tokenFn := func() (string, error) { return token, tokenErr }
	build := func() (string, error) { builds.Add(1); return "v" + token, nil }

	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second))
	now = now.Add(31 * time.Second)
	token = "gen-2"
	tokenErr = errors.New("db down")
	require.Equal(t, "vgen-1", c.get(tokenFn, build, 30*time.Second))
	require.EqualValues(t, 1, builds.Load())
	tokenErr = nil
	require.Equal(t, "vgen-2", c.get(tokenFn, build, 30*time.Second),
		"a token read failure must retry on the next call")
	require.EqualValues(t, 2, builds.Load())
}

func TestFollowCache_SingleFlightServesOldWhileRebuilding(t *testing.T) {
	var token string = "gen-1"
	c := followCache[string]{}
	tokenFn := func() (string, error) { return token, nil }
	buildCalls := 0
	buildBlock := make(chan struct{})
	buildEntered := make(chan struct{})
	build := func() (string, error) {
		buildCalls++
		if buildCalls > 1 {
			close(buildEntered)
			<-buildBlock
		}
		return "v" + token, nil
	}

	require.Equal(t, "vgen-1", c.get(tokenFn, build, 0))
	token = "gen-2"

	var wg sync.WaitGroup
	wg.Add(1)
	var rebuilt string
	go func() {
		defer wg.Done()
		rebuilt = c.get(tokenFn, build, 0)
	}()
	<-buildEntered

	// Otra llamada mientras se reconstruye debe recibir el índice anterior sin
	// bloquearse ni lanzar una segunda construcción.
	require.Equal(t, "vgen-1", c.get(tokenFn, build, 0))
	require.Equal(t, 2, buildCalls)

	close(buildBlock)
	wg.Wait()
	require.Equal(t, "vgen-2", rebuilt)
	require.Equal(t, "vgen-2", c.get(tokenFn, build, 0))
	require.Equal(t, 2, buildCalls)
}

func TestFollowCache_ConcurrentInitialBuildSingleFlight(t *testing.T) {
	c := followCache[string]{}
	var builds atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	tokenFn := func() (string, error) { return "gen-1", nil }
	build := func() (string, error) {
		if builds.Add(1) == 1 {
			close(entered)
			<-release
		}
		return "v1", nil
	}

	var wg sync.WaitGroup
	results := make([]string, 5)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = c.get(tokenFn, build, 0)
		}(i)
	}
	<-entered
	close(release)
	wg.Wait()
	require.EqualValues(t, 1, builds.Load())
	for _, r := range results {
		require.Equal(t, "v1", r)
	}
}

func TestFollowCache_InvalidateForcesRebuild(t *testing.T) {
	var builds atomic.Int32
	c := followCache[string]{}
	tokenFn := func() (string, error) { return "gen-1", nil }
	build := func() (string, error) { builds.Add(1); return "v1", nil }

	require.Equal(t, "v1", c.get(tokenFn, build, 0))
	c.invalidate()
	require.Equal(t, "v1", c.get(tokenFn, build, 0))
	require.EqualValues(t, 2, builds.Load())
}

func TestFollowRefreshIntervalEnv(t *testing.T) {
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "")
	require.Equal(t, 30*time.Second, followRefreshInterval())
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "0")
	require.Equal(t, time.Duration(0), followRefreshInterval())
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "5")
	require.Equal(t, 5*time.Second, followRefreshInterval())
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "2s")
	require.Equal(t, 2*time.Second, followRefreshInterval())
	t.Setenv("GORTEX_FOLLOW_REFRESH_INTERVAL", "bogus")
	require.Equal(t, 30*time.Second, followRefreshInterval())
}
