package http

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/frappe/pathway/internal/domain"
)

// Built in parts so no scanner reads this file as holding a key.
var githubToken = "ghp_" + strings.Repeat("a1B2", 9)

const secretPrompt = `{"model":"qwen3-4b","messages":[{"role":"user","content":"GITHUB_TOKEN=%s"}]}`

// redactingFixture is a key whose team asked for secrets to be replaced, with the access log kept.
func redactingFixture(t *testing.T) (*fixture, *bytes.Buffer) {
	t.Helper()
	f := newFixture(t, jsonEngine(`{"id":"chatcmpl-1",`+usageObject+`}`))
	f.withKey(func(k *domain.KeyRecord) { k.Secrets = domain.SecretsRedact })
	return f, captureAccess(t, f)
}

// The secrets guardrail through the chain: the engine is sent the placeholder, the caller is told which
// format was replaced, and the access line says so without the secret.
func TestATeamThatAskedHasItsSecretsReplacedBeforeTheHop(t *testing.T) {
	f, access := redactingFixture(t)

	w := f.post("/openai/v1/chat/completions", strings.Replace(secretPrompt, "%s", githubToken, 1))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body)
	}
	if sent := string(f.seen.body); strings.Contains(sent, githubToken) || !strings.Contains(sent, "GITHUB_TOKEN=[SECRET:github-token]") {
		t.Errorf("the engine was sent %s", sent)
	}
	if got := w.Header().Get("X-Grove-Redacted"); got != "github-token" {
		t.Errorf("X-Grove-Redacted = %q", got)
	}
	if line := access.String(); !strings.Contains(line, `"redacted":"github-token"`) || strings.Contains(line, githubToken) {
		t.Errorf("access line = %s", line)
	}
}

// Off unless the team asked: the prompt goes up as written and nothing says otherwise.
func TestATeamThatDidNotAskHasItsPromptForwarded(t *testing.T) {
	f := newFixture(t, jsonEngine(`{"id":"chatcmpl-1",`+usageObject+`}`))
	access := captureAccess(t, f)

	w := f.post("/openai/v1/chat/completions", strings.Replace(secretPrompt, "%s", githubToken, 1))

	if !strings.Contains(string(f.seen.body), githubToken) {
		t.Errorf("the engine was sent %s", f.seen.body)
	}
	if w.Header().Get("X-Grove-Redacted") != "" || strings.Contains(access.String(), "redacted") {
		t.Errorf("header = %q, access line = %s", w.Header().Get("X-Grove-Redacted"), access)
	}
}

// The stage runs once, above route: the model a fallback moves the request to is sent what the
// stage left, never the body the client wrote.
func TestAFallbackIsSentTheRedactedBody(t *testing.T) {
	f, backup := fallbackFixture(t, failing(http.StatusInternalServerError))
	f.withKey(func(k *domain.KeyRecord) { k.Secrets = domain.SecretsRedact })
	body := `{"model":"qwen3-4b","fallbacks":["backup"],"messages":[{"role":"user","content":"` + githubToken + `"}]}`

	w := f.post("/openai/v1/chat/completions", body)

	if w.Code != http.StatusOK || len(backup.bodies) != 1 {
		t.Fatalf("status = %d, the backup was dialled %d times", w.Code, len(backup.bodies))
	}
	for _, sent := range [][]byte{f.seen.body, backup.bodies[0]} {
		if strings.Contains(string(sent), githubToken) || !strings.Contains(string(sent), "[SECRET:github-token]") {
			t.Errorf("an engine was sent %s", sent)
		}
	}
}

// A body the stage cannot walk is refused for a team that asked, never forwarded unchecked; a team
// that did not ask is not walked at all.
func TestABodyTheStageCannotReadIsRefused(t *testing.T) {
	deep := `{"model":"qwen3-4b","messages":` + strings.Repeat("[", 600) + strings.Repeat("]", 600) + `}`
	f, _ := redactingFixture(t)

	w := f.post("/openai/v1/chat/completions", deep)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "could not be checked for secrets") || f.seen.body != nil {
		t.Errorf("status = %d, body = %s, the engine was sent %q", w.Code, w.Body, f.seen.body)
	}
	f.withKey(func(k *domain.KeyRecord) { k.Secrets = "" })
	if w := f.post("/openai/v1/chat/completions", deep); w.Code != http.StatusOK {
		t.Errorf("a team that did not ask: status = %d, body = %s", w.Code, w.Body)
	}
}
