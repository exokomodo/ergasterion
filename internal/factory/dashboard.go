package factory

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

// stateMarker is the placeholder in dashboard.html that snapshots replace with embedded state.
var stateMarker = []byte(`<script id="state" type="application/json">null</script>`)

const cacheTTL = 10 * time.Second

// Server serves the live dashboard and caches state so polling does not hammer gh.
type Server struct {
	f   *Factory
	mux *http.ServeMux

	mu    sync.Mutex
	state State
	at    time.Time
}

// NewServer returns the dashboard handler.
func NewServer(f *Factory) *Server {
	s := &Server{f: f, mux: http.NewServeMux()}
	s.mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.State(r.Context()))
	})
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardHTML)
	})
	s.mux.HandleFunc("POST /api/ready", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		unblocked, err := s.f.markReady(ctx, req.Repo, req.Number)
		msg := "labeled ready, dispatches on the next tick"
		if unblocked {
			msg = "unblocked and labeled ready, dispatches on the next tick"
		}
		return map[string]any{"message": msg, "unblocked": unblocked}, err
	}))
	s.mux.HandleFunc("POST /api/unready", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		removed, err := s.f.Unready(ctx, req.Repo, req.Number)
		msg := "moved to backlog"
		if len(removed) > 0 {
			msg = "removed " + strings.Join(removed, ", ") + ", moved to backlog"
		}
		return map[string]any{"message": msg, "removedLabels": removed}, err
	}))
	s.mux.HandleFunc("POST /api/kick", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		closePR := true
		if req.ClosePR != nil {
			closePR = *req.ClosePR
		}
		res, err := s.f.KickOut(ctx, req.Repo, req.Number, req.Text, closePR)
		return map[string]any{
			"message":        res.Message,
			"removedLabels":  res.RemovedLabels,
			"stoppedThreads": res.StoppedThreads,
			"settledThreads": res.SettledThreads,
			"closedPRs":      res.ClosedPRs,
			"warnings":       res.Warnings,
		}, err
	}))
	s.mux.HandleFunc("POST /api/deps-ok", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		err := s.f.DepsOK(ctx, req.Repo, req.Number)
		return map[string]any{"message": "labeled deps-ok, dispatches on the next tick"}, err
	}))
	s.mux.HandleFunc("POST /api/answer", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		st, err := s.f.Answer(ctx, req.Repo, req.Number, req.Text)
		msg := "answer posted, assessment started"
		if strings.TrimSpace(req.Text) == "" {
			msg = "assessment started"
		}
		return map[string]any{"message": msg, "thread": st.ThreadID, "link": st.Link}, err
	}))
	s.mux.HandleFunc("POST /api/issue", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		c, err := s.f.CreateIssue(ctx, req.Repo, req.Title, req.Body, req.Ready)
		msg := fmt.Sprintf("created #%d", c.Number)
		if c.Number == 0 {
			msg = "created the issue"
		}
		if req.Ready {
			msg += " and labeled ready, dispatches on the next tick"
		}
		if c.Number == 0 {
			msg += "; gh printed: " + c.URL
		}
		return map[string]any{"message": msg, "number": c.Number, "url": c.URL}, err
	}))
	s.mux.HandleFunc("POST /api/queue-order", s.action(func(ctx context.Context, req actionReq) (map[string]any, error) {
		q, err := s.f.SaveQueueOrder(ctx, req.Order)
		return map[string]any{"message": "queue order saved", "queue": q}, err
	}))
	return s
}

const maxBody = 256 << 10 // fits maxText characters even when every one is JSON-escaped

type actionReq struct {
	Repo    string   `json:"repo"`
	Number  int      `json:"number"`
	Text    string   `json:"text"`
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	Ready   bool     `json:"ready"`
	ClosePR *bool    `json:"closePR,omitempty"`
	Order   []string `json:"order"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// action parses the request, runs do, and reports the result. Requests have already passed guard.
func (s *Server) action(do func(context.Context, actionReq) (map[string]any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req actionReq
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "request body must be a JSON object under 256 KiB, as the dashboard sends it: " + err.Error()})
			return
		}
		// Finish the action even if the browser goes away, so a comment is never posted without its follow-up.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		// s.mu serializes actions with each other and with SetConfig; the caches are dropped either way.
		s.mu.Lock()
		out, err := do(ctx, req)
		s.at = time.Time{}
		s.f.InvalidateIssues()
		s.mu.Unlock()
		var bad InputError
		switch {
		case errors.As(err, &bad):
			writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		case err != nil:
			writeJSON(w, 502, map[string]any{"ok": false, "error": err.Error()})
		default:
			out["ok"] = true
			writeJSON(w, 200, out)
		}
	}
}

// guard rejects requests a web page on another origin could forge. The server binds to loopback,
// but any site open in the browser can still send requests to it, so every state change requires
// a JSON POST with a custom header (forcing a CORS preflight that is never answered), a same-origin
// or absent Origin, and a loopback Host (which also blocks DNS rebinding, for GETs too).
func (s *Server) guard(r *http.Request) string {
	if !loopbackHost(r.Host) {
		return "forbidden: open the dashboard at http://127.0.0.1 or http://localhost"
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return ""
	}
	if r.Method != http.MethodPost {
		return "forbidden: only POST changes state"
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return "forbidden: Content-Type must be application/json"
	}
	if r.Header.Get("X-Ergasterion") != "1" {
		return "forbidden: missing X-Ergasterion header"
	}
	scheme := "http://"
	if r.TLS != nil {
		scheme = "https://"
	}
	if o := r.Header.Get("Origin"); o != "" && o != scheme+r.Host {
		return "forbidden: cross-origin request"
	}
	s.mu.Lock()
	addr := s.f.Config.Addr
	s.mu.Unlock()
	if !loopbackAddr(addr) {
		return "actions are only available when bound to loopback: set addr to 127.0.0.1:<port> in the config"
	}
	return ""
}

// SetConfig swaps the config, so repos added or removed while running take effect.
func (s *Server) SetConfig(c *Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.f.Config, s.at = c, time.Time{}
	s.f.InvalidateToken()
	s.f.InvalidateIssues()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if why := s.guard(r); why != "" {
		http.Error(w, why, http.StatusForbidden)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// State returns cached state, rebuilding it when older than cacheTTL.
func (s *Server) State(ctx context.Context) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.at) > cacheTTL {
		// The build serves every poller for cacheTTL, so one browser going away must not cancel it.
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		s.state, s.at = s.f.BuildState(bctx), time.Now()
		s.state.Actions = loopbackAddr(s.f.Config.Addr)
	}
	return s.state
}

// Invalidate forces the next State call to rebuild with fresh issues (used after a tick).
func (s *Server) Invalidate() {
	s.mu.Lock()
	s.at = time.Time{}
	s.mu.Unlock()
	s.f.InvalidateIssues()
}

// WriteSnapshot writes a self-contained dashboard with st embedded, so it needs no server.
// encoding/json escapes <, > and & so untrusted titles cannot close the script tag.
func WriteSnapshot(w io.Writer, st State) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	embedded := append([]byte(`<script id="state" type="application/json">`), b...)
	embedded = append(embedded, "</script>"...)
	_, err = w.Write(bytes.Replace(dashboardHTML, stateMarker, embedded, 1))
	return err
}
