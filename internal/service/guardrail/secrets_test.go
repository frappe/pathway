package guardrail

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/frappe/pathway/internal/service/transform"
)

// r is a run of one character, so the samples below are assembled rather than written out whole —
// a repo secret scanner reading this file must not take a test fixture for a leaked key.
func r(s string, n int) string { return strings.Repeat(s, n) }

// Built in parts, as the format samples are, so no scanner reads this file as holding a key.
var (
	githubToken = "ghp_" + r("a1B2", 9)
	stripeKey   = "sk_live_" + r("d4", 12)
	awsKeyID    = "AKIA" + "IOSFODNN7EXAMPLE"
)

func promptBody(t *testing.T, raw string) transform.Body {
	t.Helper()
	var body transform.Body
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("fixture is not JSON: %v\n%s", err, raw)
	}
	return body
}

// The request goes on as the client wrote it but for the secret: the spacing, the order of a tool
// call's arguments, the spelling of every number and escape. A vendor's cache is keyed on those.
func TestOnlyTheSecretChangesInTheBody(t *testing.T) {
	messages := `[ {"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"read",
	  "input":{"zeta":1.0,"alpha":1e3,"big":12345678901234567890,"path":"caf\u00e9\/.env"}}]},
	 {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"GITHUB_TOKEN=` + githubToken + ` STRIPE=` + stripeKey + `"}]} ]`
	body := promptBody(t, `{"model":"m","max_tokens":1024,"messages":`+messages+`}`)

	labels, err := redactPrompt(body)

	if err != nil || !slices.Equal(labels, []string{"github-token", "stripe-secret-key"}) {
		t.Fatalf("labels = %v, %v", labels, err)
	}
	want := strings.NewReplacer(githubToken, "[SECRET:github-token]", stripeKey, "[SECRET:stripe-secret-key]").Replace(messages)
	if got := string(body["messages"]); got != want {
		t.Errorf("messages =\n%s\nwant the bytes as sent but for the two keys:\n%s", got, want)
	}
	if string(body["max_tokens"]) != "1024" {
		t.Errorf("a field with no text was touched: %s", body["max_tokens"])
	}
}

// A string with an escape in it is decoded to be read and spelt again when it held a secret: the
// model reads the same text, a private key and its line breaks gone as one.
func TestASecretInAnEscapedStringIsReplacedAndTheTextKept(t *testing.T) {
	pem := "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIabc\n-----END RSA " + "PRIVATE KEY-----"
	text := "say \"hi\" <b>&</b> é\n" + pem + "\nthen " + githubToken
	encoded, _ := json.Marshal(text)
	body := promptBody(t, `{"prompt":`+string(encoded)+`}`)

	labels, err := redactPrompt(body)

	var got string
	if err != nil || json.Unmarshal(body["prompt"], &got) != nil {
		t.Fatalf("prompt = %s, %v", body["prompt"], err)
	}
	want := "say \"hi\" <b>&</b> é\n[SECRET:private-key-block]\nthen [SECRET:github-token]"
	if got != want || !slices.Equal(labels, []string{"github-token", "private-key-block"}) {
		t.Errorf("prompt = %q, labels = %v; want %q", got, labels, want)
	}
}

// Every place a prompt puts text on either surface: a key in any of them does not go up.
func TestEveryPlaceAPromptHoldsTextIsRead(t *testing.T) {
	for name, raw := range map[string]string{
		"chat content":             `{"messages":[{"role":"user","content":"KEY"}]}`,
		"chat content part":        `{"messages":[{"role":"user","content":[{"type":"text","text":"KEY"}]}]}`,
		"chat tool call arguments": `{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"f","arguments":"{\"token\":\"KEY\"}"}}]}]}`,
		"chat tool result":         `{"messages":[{"role":"tool","tool_call_id":"call_1","content":"KEY"}]}`,
		"completions prompt":       `{"prompt":"KEY"}`,
		"completions prompt list":  `{"prompt":["one","KEY"]}`,
		"embeddings input":         `{"input":["one","KEY"]}`,
		"responses input":          `{"input":"KEY"}`,
		"responses instructions":   `{"instructions":"KEY","input":"hi"}`,
		"responses message":        `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"KEY"}]}]}`,
		"responses call arguments": `{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{\"token\":\"KEY\"}"}]}`,
		"responses call output":    `{"input":[{"type":"function_call_output","call_id":"c1","output":"KEY"}]}`,
		"anthropic system":         `{"system":"KEY","messages":[]}`,
		"anthropic system block":   `{"system":[{"type":"text","text":"KEY","cache_control":{"type":"ephemeral"}}],"messages":[]}`,
		"anthropic tool input":     `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"f","input":{"env":{"summary":"KEY"}}}]}]}`,
		"anthropic tool result":    `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"KEY"}]}]}`,
		"anthropic result block":   `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"KEY"}]}]}]}`,
	} {
		body := promptBody(t, strings.ReplaceAll(raw, "KEY", "token "+githubToken))
		labels, err := redactPrompt(body)
		if err != nil || !slices.Equal(labels, []string{"github-token"}) {
			t.Errorf("%s: labels = %v, %v", name, labels, err)
		}
		sent, _ := json.Marshal(body)
		if strings.Contains(string(sent), githubToken) || !strings.Contains(string(sent), "token [SECRET:github-token]") {
			t.Errorf("%s: forwarded %s", name, sent)
		}
	}
}

// What the model does not read as text is not opened, however much it looks like a key: a
// thinking block is signed and a rewritten one is refused, an encrypted blob is opaque, a
// presigned image URL carries the access key id the vendor fetches it with.
func TestWhatIsNotPromptTextGoesUpAsSent(t *testing.T) {
	raw := `{"model":"` + githubToken + `","metadata":{"user_id":"` + githubToken + `"},
	 "tools":[{"name":"deploy","description":"use ` + githubToken + `","input_schema":{"type":"object"}}],
	 "input":[{"type":"reasoning","id":"rs_1","encrypted_content":"` + githubToken + `","summary":[{"type":"summary_text","text":"` + githubToken + `"}]},
	          {"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://b.s3.amazonaws.com/a.png?X-Amz-Credential=` + awsKeyID + `"}]}],
	 "messages":[{"role":"assistant","content":[
	   {"type":"thinking","thinking":"the key is ` + githubToken + `","signature":"` + githubToken + `"},
	   {"type":"redacted_thinking","data":"` + githubToken + `"},
	   {"type":"tool_use","id":"` + githubToken + `","name":"` + githubToken + `","input":{}}]},
	  {"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://x/?k=` + githubToken + `"}},
	   {"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + githubToken + `"}}]}]}`
	body := promptBody(t, raw)
	before := promptBody(t, raw)

	labels, err := redactPrompt(body)

	if err != nil || len(labels) != 0 {
		t.Fatalf("labels = %v, %v; want nothing replaced", labels, err)
	}
	for field := range before {
		if string(body[field]) != string(before[field]) {
			t.Errorf("%s was rewritten:\n%s", field, body[field])
		}
	}
}

// 0x and 64 hex is a private key and every transaction hash: the log redacts it, a request keeps it.
func TestATransactionHashGoesUpAsSent(t *testing.T) {
	hash := "0x" + r("a", 64)
	body := promptBody(t, `{"messages":[{"role":"user","content":"why did `+hash+` revert?"}]}`)

	labels, err := redactPrompt(body)

	if err != nil || len(labels) != 0 || !strings.Contains(string(body["messages"]), hash) {
		t.Errorf("labels = %v, %v, messages = %s", labels, err, body["messages"])
	}
	if _, logged := RedactSecrets(hash); !logged {
		t.Error("the payload log no longer redacts the shape")
	}
}

// The walk is handed bytes a client wrote. Cut anywhere, or nested without end, it answers with
// an error and never a panic: redactPrompt turns that into a refusal.
func TestAValueTheWalkCannotReadIsAnError(t *testing.T) {
	whole := `[{"role":"user","content":[{"type":"text","text":"a \"quoted\" ` + githubToken + `"}],"n":[1,true,null,{}]}]`
	for cut := range len(whole) {
		walk := textWalk{raw: []byte(whole[:cut])}
		if err := walk.run(keyed); err == nil && strings.TrimSpace(whole[:cut]) != "" {
			t.Errorf("cut at %d read as whole: %s", cut, whole[:cut])
		}
	}
	for name, raw := range map[string]string{
		"too deep":       strings.Repeat("[", maxDepth+1) + strings.Repeat("]", maxDepth+1),
		"two values":     `"a" "b"`,
		"a bad escape":   `{"content":"\x"}`,
		"a member alone": `{"content"}`,
	} {
		walk := textWalk{raw: []byte(raw)}
		if err := walk.run(text); err == nil {
			t.Errorf("%s was read without error", name)
		}
	}
}

// One sample per format OpenRouter lists, each under its label.
func TestEverySecretFormatIsRedacted(t *testing.T) {
	for label, secret := range map[string]string{
		"grove-api-key":                "gr_" + r("k", 32),
		"private-key-block":            "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIabc\n-----END RSA " + "PRIVATE KEY-----",
		"aws-access-key-id":            "AKIA" + "IOSFODNN7EXAMPLE",
		"github-fine-grained-pat":      "github_pat_" + r("A", 22) + "_" + r("b", 59),
		"github-token":                 "ghp_" + r("a", 36),
		"gitlab-personal-access-token": "glpat-" + r("x", 20),
		"openai-api-key":               "sk-proj-" + r("x", 40),
		"openai-legacy-api-key":        "sk-" + r("a", 20) + "T3BlbkFJ" + r("b", 20),
		"anthropic-api-key":            "sk-ant-api03-" + r("x", 90) + "AA",
		"openrouter-api-key":           "sk-or-v1-" + r("a", 64),
		"google-api-key":               "AIza" + r("b", 35),
		"google-oauth-client-secret":   "GOCSPX-" + r("c", 28),
		"stripe-secret-key":            "sk_live_" + r("d", 24),
		"slack-token":                  "xoxb-" + "123456789012-" + "abcDEF",
		"slack-legacy-workspace-token": "xoxa-" + "2-" + r("j", 16),
		"slack-app-token":              "xapp-" + "1-A0123-1234-abcdef",
		"slack-webhook-url":            "https://hooks.slack.com/services/" + "T000/B000/XXXX",
		"npm-access-token":             "npm_" + r("e", 36),
		"sendgrid-api-key":             "SG." + r("f", 22) + "." + r("g", 43),
		"huggingface-access-token":     "hf_" + r("h", 34),
		"databricks-api-token":         "dapi" + r("a", 32),
		"atlassian-api-token":          "ATATT3" + r("x", 190),
		"doppler-token":                "dp.pt." + r("z", 43),
		"linear-api-key":               "lin_api_" + r("q", 40),
		"shopify-access-token":         "shpat_" + r("a", 32),
		"telegram-bot-token":           "123456789:AA" + r("x", 33),
		"age-secret-key":               "AGE-SECRET-KEY-1" + r("Q", 58),
		"json-web-token":               "eyJ" + "hbGciOiJIUzI1NiJ9" + ".eyJ" + "zdWIiOiIxMjM0In0" + "." + r("s", 16),
		"bitcoin-extended-private-key": "xprv" + r("9", 108),
		"ethereum-private-key":         "0x" + r("a", 64),
		"pypi-upload-token":            "pypi-AgEIcHlwaS5vcmc" + r("x", 60),
		"digitalocean-token":           "dop_v1_" + r("a", 64),
	} {
		got, changed := RedactSecrets("my key is " + secret + " ok")
		if want := "my key is [SECRET:" + label + "] ok"; !changed || got != want {
			t.Errorf("%s: got %q, want %q", label, got, want)
		}
	}
	// OpenRouter lists 33; its two Bitcoin WIF formats are left out on purpose, and Grove's own added.
	if len(secretFormats) != 32 {
		t.Errorf("%d formats, want OpenRouter's 33 less the two WIF plus Grove's", len(secretFormats))
	}
}

// A known prefix is enough: a key of a length no format documents is still caught, and so is an
// OpenAI key without the marker older ones carried, and a private key cut off before its end line.
func TestAPrefixIsEnoughWhateverTheLength(t *testing.T) {
	for label, secret := range map[string]string{
		"aws-access-key-id":        "AKIA" + r("Z", 20),
		"github-token":             "ghp_" + r("a", 20),
		"openrouter-api-key":       "sk-or-v1-" + r("a", 63),
		"openai-api-key":           "sk-proj-" + r("Q", 120),
		"anthropic-api-key":        "sk-ant-api03-" + r("x", 30),
		"huggingface-access-token": "hf_" + r("h", 50),
		"private-key-block":        "-----BEGIN " + "PRIVATE KEY-----\nMIIcutoff",
		"slack-webhook-url":        "https://hooks.slack.com/" + "workflows/T000/A000/XXXX",
	} {
		got, _ := RedactSecrets("key " + secret)
		if want := "key [SECRET:" + label + "]"; got != want {
			t.Errorf("%s: got %q, want %q", label, got, want)
		}
	}
}

// Below the floor a prefix is a name, not a key — and the three strict shapes stay strict.
func TestNamesAndNearMissesAreKept(t *testing.T) {
	for _, text := range []string{
		"hf_token", "ghp_example", "gr_demo", "sk-learn", "sk-or-v1-short", "npm_install", "AKIA" + r("A", 11),
		"0x" + r("a", 63), // an Ethereum key is exactly 64 hex
		"K" + r("z", 51),  // WIF-shaped: not detected, by choice
		"eyJhbGciOi only one part",
		"ask-the-team about sk- prefixes and the eyJ header",
		"dapi is a word",
	} {
		if got, changed := RedactSecrets(text); changed {
			t.Errorf("%q was redacted to %q", text, got)
		}
	}
}
