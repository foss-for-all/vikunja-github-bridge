// Package httpapi serves the bridge endpoints. Only /gh is ever exposed
// publicly; /vk, /healthz and /metrics stay on the internal network
// (DEPLOY 1).
package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/metrics"
	"github.com/OctopusET/ghvk/internal/vk"
)

// Status is what /healthz reports. The sync package implements it once the
// queue exists.
type Status interface {
	QueueDepth() int
	// LastReconcile is the zero time until the first successful run.
	LastReconcile() time.Time
}

// Sink receives events that survived verification and filtering. The
// coalescing queue takes this place in M3; until then it only logs.
type Sink interface {
	GitHub(*gh.Event)
	Vikunja(*vk.Event)
}

// DeliveryStore blocks redelivered GitHub webhooks.
type DeliveryStore interface {
	// SeenDelivery records id and reports whether it was already recorded.
	SeenDelivery(id string) (bool, error)
}

type Options struct {
	Config     *config.Config
	Secrets    *config.Secrets
	Deliveries DeliveryStore
	Sink       Sink
	Status     Status
	Metrics    *metrics.Metrics
	Log        *slog.Logger
}

type Server struct {
	cfg        *config.Config
	secrets    *config.Secrets
	deliveries DeliveryStore
	sink       Sink
	status     Status
	metrics    *metrics.Metrics
	log        *slog.Logger

	repos map[string]bool // configured repos, for the unmapped filter
	mux   *http.ServeMux
}

func New(o Options) *Server {
	if o.Metrics == nil {
		o.Metrics = metrics.New()
	}
	s := &Server{
		cfg:        o.Config,
		secrets:    o.Secrets,
		deliveries: o.Deliveries,
		sink:       o.Sink,
		status:     o.Status,
		metrics:    o.Metrics,
		log:        o.Log,
		repos:      make(map[string]bool, len(o.Config.Mappings)),
		mux:        http.NewServeMux(),
	}
	for _, m := range o.Config.Mappings {
		s.repos[m.Repo] = true
	}
	s.mux.HandleFunc("POST /gh", s.github)
	s.mux.HandleFunc("POST /vk", s.vikunja)
	s.mux.HandleFunc("GET /healthz", s.healthz)
	s.mux.HandleFunc("GET /metrics", s.metricsHandler)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

type health struct {
	OK            bool   `json:"ok"`
	Queue         int    `json:"queue"`
	LastReconcile string `json:"last_reconcile"`
}

// metricsHandler serves the Prometheus exposition. Like /healthz it reads only
// memory, so a scrape can never queue behind the worker on the single database
// connection.
func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.Write(w, s.status.QueueDepth())
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	h := health{OK: true, Queue: s.status.QueueDepth()}
	if t := s.status.LastReconcile(); !t.IsZero() {
		h.LastReconcile = t.UTC().Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(h); err != nil {
		s.log.Debug("healthz write failed", "err", err)
	}
}
