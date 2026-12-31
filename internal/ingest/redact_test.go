package ingest

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentcli.local/ai/internal/provider"
)

func TestRedactorGenericPatterns(t *testing.T) {
	r := &Redactor{
		patterns: buildGenericRedactionPatterns(),
	}

	tests := []struct {
		input string
		want  string
	}{
		{
			input: "Phone: 01789196633",
			want:  "Phone: [REDACTED_PHONE]",
		},
		{
			input: "Dial +49 178 9196633 for help",
			want:  "Dial [REDACTED_PHONE] for help",
		},
		{
			input: "API key is " + "sk-" + "12345678901234567890abcdef",
			want:  "API key is [REDACTED_API_KEY]",
		},
		{
			input: "GitHub token: " + "ghp_" + "123456789012345678901234567890123456",
			want:  "GitHub token: [REDACTED_TOKEN]",
		},
		{
			input: "password: \"supersecretphrase123\"",
			want:  "password: \"[REDACTED_PASSWORD]\"",
		},
		{
			input: "Optimizations and automations should not be broken",
			want:  "Optimizations and automations should not be broken",
		},
	}

	for _, tt := range tests {
		got := r.Redact(tt.input)
		if got != tt.want {
			t.Errorf("Redact(%q) =\n  %q\nwant:\n  %q", tt.input, got, tt.want)
		}
	}
}

func TestRedactorDiscoveredSecrets(t *testing.T) {
	r := &Redactor{
		secrets: []string{"custom_secret_key_999", "confidential_word"},
	}

	input := "Connecting with custom_secret_key_999 and confidential_word to server"
	got := r.Redact(input)
	want := "Connecting with [REDACTED_SECRET] and [REDACTED_SECRET] to server"

	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(got, "custom_secret") || strings.Contains(got, "confidential") {
		t.Errorf("failed to redact discovered secret: %q", got)
	}
}

func TestLoginNameDropsWindowsDomain(t *testing.T) {
	for input, want := range map[string]string{`DESKTOP-1\someone`: "someone", "someone": "someone", "": ""} {
		if got := loginName(input); got != want {
			t.Errorf("loginName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestProcessEnvironmentSecretsAreFoundByName(t *testing.T) {
	t.Setenv("MADEUP_PW", "made-up-pw-value")
	t.Setenv("MADEUP_COOKIES_", "made-up-cookie-value")
	t.Setenv("MADEUP_TOKEN", "made-up-token-value")
	t.Setenv("MADEUP_COLOR", "made-up-color-value")
	seen := map[string]struct{}{}
	scanProcessEnvironment(seen, nil)
	for value, want := range map[string]bool{
		"made-up-pw-value": true, "made-up-cookie-value": true, "made-up-token-value": true, "made-up-color-value": false,
	} {
		if _, got := seen[value]; got != want {
			t.Errorf("%s collected = %v, want %v", value, got, want)
		}
	}
}

func TestSecretsInsideJSONAreRedacted(t *testing.T) {
	secret := `pa"ss\wörd<1>"`
	r := &Redactor{secrets: withEscapedForms([]string{secret}), patterns: buildGenericRedactionPatterns()}
	token := "ghp_" + strings.Repeat("a1", 12)
	arguments, err := json.Marshal(map[string]string{"command": "login " + secret + "\n" + token, "note": "<kept>"})
	if err != nil {
		t.Fatal(err)
	}
	nested, err := json.Marshal(map[string]string{"output": string(arguments)})
	if err != nil {
		t.Fatal(err)
	}
	turn := provider.TurnInfo{Role: "tool", ToolCall: "Bash", ToolArguments: arguments, Content: "read: " + string(nested)}
	content := pointContent(turn, r)
	first, _, _ := strings.Cut(content, "\n")
	if want := `{"command":"login [REDACTED_SECRET]\n[REDACTED_TOKEN]","note":"\u003ckept\u003e"}`; first != want {
		t.Errorf("arguments = %s, want %s", first, want)
	}
	if final := r.Redact(content); strings.Contains(final, "rd") && strings.Contains(final, "pa") && strings.Contains(final, `ss\`) {
		t.Errorf("an escaped secret is left: %s", final)
	}
	for _, form := range []string{jsonEscapedASCII(secret), jsonEscaped(jsonEscaped(secret))} {
		if got := r.Redact("x " + form + " y"); got != "x [REDACTED_SECRET] y" {
			t.Errorf("Redact(%s) = %s", form, got)
		}
	}
}

func TestNothingIsPublishedWithoutRedactionWords(t *testing.T) {
	for name, content := range map[string]string{
		"missing": "-", "empty": "# only a comment\n", "utf-16": "w\x00o\x00r\x00d\x00", "not utf-8": "w\xf6rd",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			claudeFixture(t, home, soloClaude, "question")
			fake := newFakeQdrant(t)
			cfg := testConfig(t, fake)
			t.Setenv(EnvRedactWords, "")
			if content != "-" {
				path := filepath.Join(home, "words")
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(EnvRedactFile, path)
			}
			if _, err := Run(context.Background(), cfg, Options{}); err == nil {
				t.Error("a pass ran without redaction words")
			}
			if _, err := NewWatcher(cfg, Options{}, time.Second); err == nil {
				t.Error("a watch started without redaction words")
			}
			if len(fake.snapshot()) != 0 {
				t.Error("points were published")
			}
			if _, err := Run(context.Background(), cfg, Options{NoRedact: true}); err != nil {
				t.Errorf("--no-redact: %v", err)
			}
		})
	}
}

func TestWordsFileOfAWindowsEditor(t *testing.T) {
	words, err := parseWords([]byte("\xef\xbb\xbfalpha\r\n# note\r\nbeta word\r\nab\r\n"))
	if err != nil || !slices.Equal(words, []string{"alpha", "beta word"}) {
		t.Fatalf("words = %q, %v", words, err)
	}
}

func TestProgressTitlesAreRedacted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeFixture(t, home, soloClaude, "tell made-up-redaction-word something")
	fake := newFakeQdrant(t)
	cfg := testConfig(t, fake)
	var title string
	if _, err := Run(context.Background(), cfg, Options{OnProgress: func(e ProgressEvent) { title = e.Result.Title }}); err != nil {
		t.Fatal(err)
	}
	if title != "tell [REDACTED_SECRET] something" {
		t.Fatalf("title = %q", title)
	}
}

func TestEnvironmentValuesThatLookLikePathsOrAddresses(t *testing.T) {
	existing := t.TempDir()
	seen := map[string]struct{}{}
	for _, value := range []string{
		"/9j/4AAQSkZJRgABAQ==", existing, filepath.Join(existing, "not-yet.key"), "https://example.org/hook",
		"https://someone:made-up-pass@example.org/x", "https://example.org/?key=made-up",
	} {
		addSecret(seen, value, nil)
	}
	want := []string{"/9j/4AAQSkZJRgABAQ==", "https://example.org/?key=made-up", "https://someone:made-up-pass@example.org/x", "made-up-pass"}
	if got := slices.Sorted(maps.Keys(seen)); !slices.Equal(got, want) {
		t.Fatalf("collected %q, want %q", got, want)
	}
}

// On Unraid this removed "and", "login" and "account" from every chat.
func TestRootAccountDescriptionIsNotAName(t *testing.T) {
	seen := map[string]struct{}{}
	addIdentity(seen, "root", "Console and webGui login account")
	if len(seen) != 0 {
		t.Errorf("collected %v from the root account", seen)
	}
	addIdentity(seen, `PC\someone`, "Made Up Person")
	if got, want := slices.Sorted(maps.Keys(seen)), []string{"Made", "Person", "someone"}; !slices.Equal(got, want) {
		t.Errorf("collected %q, want %q", got, want)
	}
}
