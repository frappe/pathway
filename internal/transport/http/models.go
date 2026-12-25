package http

import (
	"cmp"
	"net/http"
	"strings"
	"time"

	"github.com/frappe/pathway/internal/domain"
	"github.com/frappe/pathway/internal/service/admission"
	"github.com/frappe/pathway/internal/service/catalog"
	"github.com/frappe/pathway/internal/transport/http/middleware"
	"github.com/frappe/pathway/internal/transport/respond"
)

// GET /v1/models — the gateway answers directly with the models THIS key may use, instead of
// proxying to a single engine (which only knows its own model).

type modelObject struct {
	ID                        string   `json:"id"`
	Object                    string   `json:"object"`
	Created                   int64    `json:"created"`
	OwnedBy                   string   `json:"owned_by"`
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts,omitempty"`
}

// Each surface lists only what is callable through it: nothing translates, so a model whose every
// placement speaks the other dialect would 404 there and is left off.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if models, ok := s.modelsForCaller(w, r, domain.DialectOpenAI); ok {
		writeModelList(w, models)
	}
}

// The same allow-list under /anthropic, in that dialect's shape.
func (s *Server) handleAnthropicModels(w http.ResponseWriter, r *http.Request) {
	if models, ok := s.modelsForCaller(w, r, domain.DialectAnthropic); ok {
		writeAnthropicModelList(w, models)
	}
}

// A body sent to the list is a request meant for an inference path, so the answer names the method.
func modelListIsGetOnly(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", http.MethodGet)
	respond.TypedErrorFor(w, r, http.StatusMethodNotAllowed, "invalid_request_error",
		r.Method+" "+r.URL.Path+" is not allowed: the model list is GET only")
}

// modelsForCaller resolves the caller to the models they may see on a dialect's surface, writing
// the refusal itself when there are none to show.
func (s *Server) modelsForCaller(w http.ResponseWriter, r *http.Request, dialect string) ([]catalog.Listed, bool) {
	identity, ok := s.identifyCaller(w, r)
	if !ok {
		return nil, false
	}
	models, err := s.catalog.ForIdentity(r.Context(), identity, dialect)
	if err != nil {
		middleware.Deny(w, r, err)
		return nil, false
	}
	return models, true
}

// identifyCaller resolves the caller of an endpoint the gateway answers itself, writing the
// refusal when there is no one to answer.
func (s *Server) identifyCaller(w http.ResponseWriter, r *http.Request) (admission.Identity, bool) {
	identity, err := s.admission.Identify(r.Context(), middleware.Credential(r))
	if err != nil {
		middleware.Deny(w, r, err)
		return admission.Identity{}, false
	}
	// Attribute the access line: auth happens here rather than in the chain, so the accesslog
	// stage wrapped around this handler would otherwise log every keyed call as anonymous.
	middleware.From(r).Identity = identity
	// Revoked/inactive is refused. Over budget is not: what a key may see and what it has left
	// are separate questions, so only inference is blocked.
	if identity.Key.Status != "active" {
		middleware.Deny(w, r, domain.Deny(http.StatusUnauthorized, "unknown or revoked api key"))
		return admission.Identity{}, false
	}
	if err := domain.GeographyDenial(identity.Key, s.deps.Geography); err != nil {
		middleware.Deny(w, r, err)
		return admission.Identity{}, false
	}
	if err := domain.AddressDenial(identity.Key, middleware.ClientIP(r)); err != nil {
		middleware.Deny(w, r, err)
		return admission.Identity{}, false
	}
	return identity, true
}

// The id is `<provider>/<model>`, so owned_by is read off the id itself rather than pushed as a
// second field that could drift from it. An unprefixed id predates providers — it is ours.
func ownerOf(id string) string {
	if provider, _, found := strings.Cut(id, "/"); found {
		return provider
	}
	return "frappe"
}

func writeModelList(w http.ResponseWriter, models []catalog.Listed) {
	created := time.Now().Unix()
	data := make([]modelObject, 0, len(models))
	for _, model := range models {
		data = append(data, modelObject{
			ID: model.ID, Object: "model", Created: created, OwnedBy: ownerOf(model.ID),
			SupportedReasoningEfforts: model.SupportedReasoningEfforts,
		})
	}
	respond.JSON(w, map[string]any{"object": "list", "data": data})
}

type anthropicModelObject struct {
	Type                      string   `json:"type"`
	ID                        string   `json:"id"`
	DisplayName               string   `json:"display_name"`
	CreatedAt                 string   `json:"created_at"`
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts,omitempty"`
}

func writeAnthropicModelList(w http.ResponseWriter, models []catalog.Listed) {
	created := time.Now().UTC().Format(time.RFC3339)
	data := make([]anthropicModelObject, 0, len(models))
	for _, model := range models {
		data = append(data, anthropicModelObject{
			Type: "model", ID: model.ID, DisplayName: cmp.Or(model.DisplayName, model.ID), CreatedAt: created,
			SupportedReasoningEfforts: model.SupportedReasoningEfforts,
		})
	}
	// first_id/last_id are pagination cursors; the whole list fits in one page, so they simply
	// name its edges and has_more stays false.
	var first, last any
	if len(data) > 0 {
		first, last = data[0].ID, data[len(data)-1].ID
	}
	respond.JSON(w, map[string]any{"data": data, "has_more": false, "first_id": first, "last_id": last})
}
