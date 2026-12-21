package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// tileProxy fetches map tiles on the server and caches them, so browsers
// never contact a tile provider: the areas people look at (where private
// nodes are) stay between them and this server.
type tileProxy struct {
	dir    string
	client *http.Client
	sem    chan struct{}
}

type tileStyle struct {
	url     string // {s} {z} {x} {y}
	subs    []string
	maxZoom int
}

var tileStyles = map[string]tileStyle{
	// "dark" is the OpenStreetMap tile darkened in the browser with a CSS filter.
	"osm":  {"https://tile.openstreetmap.org/{z}/{x}/{y}.png", []string{""}, 19},
	"topo": {"https://{s}.tile.opentopomap.org/{z}/{x}/{y}.png", []string{"a", "b", "c"}, 17},
}

const tileTTL = 30 * 24 * time.Hour

func newTileProxy(dir string) *tileProxy {
	if dir != "" {
		os.MkdirAll(dir, 0o700)
	}
	return &tileProxy{dir: dir, sem: make(chan struct{}, 6), client: &http.Client{Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("no redirects") }}}
}

func (t *tileProxy) serve(w http.ResponseWriter, r *http.Request) {
	style, ok := tileStyles[r.PathValue("style")]
	z, ez := strconv.Atoi(r.PathValue("z"))
	x, ex := strconv.Atoi(r.PathValue("x"))
	y, ey := strconv.Atoi(strings.TrimSuffix(r.PathValue("y"), ".png"))
	if !ok || ez != nil || ex != nil || ey != nil || z < 0 || z > style.maxZoom || x < 0 || y < 0 || x >= 1<<z || y >= 1<<z {
		http.NotFound(w, r)
		return
	}
	name := r.PathValue("style")
	cache := ""
	if t.dir != "" {
		cache = filepath.Join(t.dir, name, strconv.Itoa(z), strconv.Itoa(x), strconv.Itoa(y)+".png")
		if st, err := os.Stat(cache); err == nil && time.Since(st.ModTime()) < tileTTL {
			if b, err := os.ReadFile(cache); err == nil {
				writeTile(w, b)
				return
			}
		}
	}
	select {
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
	case <-r.Context().Done():
		return
	}
	sub := style.subs[(x+y)%len(style.subs)]
	u := strings.NewReplacer("{s}", sub, "{z}", strconv.Itoa(z), "{x}", strconv.Itoa(x), "{y}", strconv.Itoa(y)).Replace(style.url)
	c, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(c, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "tdoa-map-cache/1.0 (server-side tile cache)")
	resp, err := t.client.Do(req)
	if err != nil {
		// Serve a stale copy rather than nothing.
		if b, e := os.ReadFile(cache); cache != "" && e == nil {
			writeTile(w, b)
			return
		}
		http.Error(w, "tile unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		http.Error(w, fmt.Sprintf("tile server said %d", resp.StatusCode), http.StatusBadGateway)
		return
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		http.Error(w, "tile unavailable", http.StatusBadGateway)
		return
	}
	if cache != "" {
		os.MkdirAll(filepath.Dir(cache), 0o700)
		tmp := cache + ".tmp" + strconv.FormatInt(time.Now().UnixNano(), 36)
		if os.WriteFile(tmp, b, 0o600) == nil {
			os.Rename(tmp, cache)
		}
	}
	writeTile(w, b)
}

func writeTile(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Write(b)
}
