package mcp

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultFollowRefreshInterval = 30 * time.Second

// followRefreshInterval decide cada cuánto se consulta el token del store.
// Acepta segundos (enteros o decimales) o una duración Go; vacío o inválido
// usa 30s y <=0 significa comprobar en cada llamada.
func followRefreshInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("GORTEX_FOLLOW_REFRESH_INTERVAL"))
	if raw == "" {
		return defaultFollowRefreshInterval
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs * float64(time.Second))
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return 0
		}
		return d
	}
	return defaultFollowRefreshInterval
}

// followCache mantiene un valor derivado del store y lo refresca cuando cambia
// el token de generación. Sirve el snapshot anterior mientras reconstruye,
// single-flight para no duplicar builds, y deja de marcar el check como hecho
// ante fallos para reintentar sin esperar el intervalo.
// Pico de memoria: durante el rebuild coexisten el valor viejo y el nuevo;
// el swap es atómico bajo mutex y, al soltar la última referencia, el viejo
// queda para GC (no hay ninguna goroutine de fondo reteniéndolo).
type followCache[T any] struct {
	mu        sync.Mutex
	value     T
	valid     bool
	token     string
	lastCheck time.Time
	inflight  chan struct{}
	epoch     uint64
	nowFn     func() time.Time
}

func (c *followCache[T]) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *followCache[T]) get(tokenFn func() (string, error), buildFn func() (T, error), interval time.Duration) T {
	c.mu.Lock()
	// Si ya hay un valor válido y una reconstrucción en curso, este llamador
	// recibe el snapshot viejo sin bloquearse.
	if c.valid && c.inflight != nil {
		v := c.value
		c.mu.Unlock()
		return v
	}
	if c.valid && interval > 0 && !c.lastCheck.IsZero() && c.now().Sub(c.lastCheck) < interval {
		v := c.value
		c.mu.Unlock()
		return v
	}
	if c.inflight != nil {
		// Construcción inicial concurrente: esperamos al único build en curso.
		ch := c.inflight
		c.mu.Unlock()
		<-ch
		c.mu.Lock()
		v, ok := c.value, c.valid
		c.mu.Unlock()
		if ok {
			return v
		}
		var zero T
		return zero
	}
	wasValid := c.valid
	oldValue := c.value
	oldToken := c.token
	epoch := c.epoch
	ch := make(chan struct{})
	c.inflight = ch
	c.mu.Unlock()

	release := func(resetCheck bool) {
		c.mu.Lock()
		if c.inflight == ch {
			c.inflight = nil
		}
		if resetCheck && c.epoch == epoch {
			c.lastCheck = time.Time{}
		}
		close(ch)
		c.mu.Unlock()
	}

	tok, tokErr := tokenFn()
	if tokErr != nil {
		release(true)
		if wasValid {
			return oldValue
		}
		var zero T
		return zero
	}
	if wasValid && tok == oldToken {
		// Misma generación: solo actualizamos el instante del último check.
		c.mu.Lock()
		if c.inflight == ch {
			c.inflight = nil
		}
		if c.epoch == epoch {
			c.lastCheck = c.now()
		}
		v, ok := c.value, c.valid
		close(ch)
		c.mu.Unlock()
		if ok {
			return v
		}
		if wasValid {
			return oldValue
		}
		var zero T
		return zero
	}

	newVal, buildErr := buildFn()
	if buildErr != nil {
		release(true)
		if wasValid {
			return oldValue
		}
		var zero T
		return zero
	}
	c.mu.Lock()
	if c.inflight == ch {
		c.inflight = nil
	}
	// Si invalidate() cambió el epoch mientras construíamos, no publicamos el
	// resultado para no resucitar una caché obsoleta.
	committed := c.epoch == epoch
	if committed {
		c.value = newVal
		c.valid = true
		c.token = tok
		c.lastCheck = c.now()
	}
	close(ch)
	v, ok := c.value, c.valid
	c.mu.Unlock()
	if committed {
		return newVal
	}
	if ok {
		return v
	}
	if wasValid {
		return oldValue
	}
	var zero T
	return zero
}

func (c *followCache[T]) invalidate() {
	// El epoch invalida además cualquier build que esté en vuelo.
	c.mu.Lock()
	c.epoch++
	c.valid = false
	c.token = ""
	c.lastCheck = time.Time{}
	var zero T
	c.value = zero
	c.mu.Unlock()
}
