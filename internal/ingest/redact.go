package ingest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type patternRule struct {
	re   *regexp.Regexp
	repl string
}

// Redactor scrubs sensitive personal information, credentials, phone numbers,
// and environment secrets from text before ingestion.
// No sensitive values or names are hardcoded in the codebase: all redactions
// use generic token/phone/credential patterns, system identity discovery,
// local environment files, and user-defined local config (~/.config/agent-cli/redact.words).
type Redactor struct {
	secrets  []string
	patterns []patternRule
}

// ErrNoRedactionWords reports that the user's own words to redact are missing.
// Publishing without them cannot be undone by adding them later, so nothing is
// published at all unless redaction is switched off on purpose.
var ErrNoRedactionWords = errors.New("no redaction words: list names and secrets, one per line, in " +
	"~/.config/agent-cli/redact.words (or the file named by " + EnvRedactFile + "), or give --no-redact")

// EnvRedactFile names a words file kept somewhere else than in the home
// directory; EnvRedactWords holds further words, separated by commas.
const (
	EnvRedactFile  = "AI_INGEST_REDACT_FILE"
	EnvRedactWords = "AI_INGEST_REDACT_WORDS"
)

// NewRedactor initializes generic redaction patterns and discovers local secrets
// from the operating system, environment, and user configuration files. It
// fails when the user's words cannot be read or there are none.
func NewRedactor() (*Redactor, error) {
	words, err := configuredWords()
	if err != nil {
		return nil, err
	}
	return &Redactor{
		secrets:  withEscapedForms(discoverLocalSecrets(words)),
		patterns: buildGenericRedactionPatterns(),
	}, nil
}

func discoverLocalSecrets(words []string) []string {
	seen := make(map[string]struct{})
	for _, word := range words {
		seen[word] = struct{}{}
	}

	ignoredValues := map[string]struct{}{
		"true": {}, "false": {}, "192.168.2.1": {}, "192.168.2.11": {}, "192.168.2.10": {},
		"192.168.2.4": {}, "sysadmin": {}, "root": {}, "bazzite": {}, "ai_history": {},
		"none": {}, "null": {}, "localhost": {}, "127.0.0.1": {},
	}

	scanUserIdentity(seen)
	scanEnvironmentFiles(seen, ignoredValues)
	scanProcessEnvironment(seen, ignoredValues)

	return slices.Collect(maps.Keys(seen))
}

// withEscapedForms adds how each secret is written inside JSON, once and twice
// encoded: tool output is full of it. Longer ones come first, so that they
// match before a secret they contain.
func withEscapedForms(secrets []string) []string {
	all := make(map[string]struct{}, len(secrets))
	for _, secret := range secrets {
		all[secret] = struct{}{}
		for _, escape := range []func(string) string{jsonEscaped, jsonEscapedHTML, jsonEscapedASCII} {
			once := escape(secret)
			all[once] = struct{}{}
			all[escape(once)] = struct{}{}
		}
	}
	forms := slices.Collect(maps.Keys(all))
	sort.Slice(forms, func(i, j int) bool {
		if len(forms[i]) != len(forms[j]) {
			return len(forms[i]) > len(forms[j])
		}
		return forms[i] < forms[j]
	})
	return forms
}

// jsonEscaped is s as the inside of a JSON string.
func jsonEscaped(s string) string {
	var b strings.Builder
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(s) != nil {
		return s
	}
	quoted := strings.TrimSpace(b.String())
	return quoted[1 : len(quoted)-1]
}

// jsonEscapedHTML also escapes <, > and &, as Go does by default.
func jsonEscapedHTML(s string) string {
	return strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(jsonEscaped(s))
}

// jsonEscapedASCII also escapes everything outside ASCII, as Python does.
func jsonEscapedASCII(s string) string {
	var b strings.Builder
	for _, r := range jsonEscaped(s) {
		if r < 0x80 {
			b.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, `\u%04x`, unit)
		}
	}
	return b.String()
}

func scanUserIdentity(seen map[string]struct{}) {
	if u, err := user.Current(); err == nil {
		addIdentity(seen, u.Username, u.Name)
	}
}

// addIdentity records an account's login and the parts of the person's name.
// The root account belongs to nobody: its "name" is a description such as
// "Console and webGui login account", whose words are in every other text.
func addIdentity(seen map[string]struct{}, username, fullName string) {
	login := loginName(username)
	if login == "root" {
		return
	}
	for _, part := range append([]string{login}, strings.Fields(fullName)...) {
		if len(part) >= 3 {
			seen[part] = struct{}{}
		}
	}
}

// loginName drops the domain or computer name Windows puts before an account
// ("PC\\name"): only the bare name occurs in paths and text.
func loginName(username string) string {
	return username[strings.LastIndexByte(username, '\\')+1:]
}

// configuredWords returns the user's own words. One of the possible files is
// enough, but one that exists and cannot be used is an error.
func configuredWords() ([]string, error) {
	var words []string
	files := []string{os.Getenv(EnvRedactFile)}
	if files[0] == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("finding the redaction words: %w", err)
		}
		files = []string{
			filepath.Join(home, ".config", "agent-cli", "redact.words"),
			filepath.Join(home, ".config", "agent-cli", "redact.conf"),
		}
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading the redaction words: %w", err)
		}
		found, err := parseWords(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		words = append(words, found...)
	}
	for _, word := range strings.Split(os.Getenv(EnvRedactWords), ",") {
		if word = strings.TrimSpace(word); len(word) >= 3 {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return nil, ErrNoRedactionWords
	}
	return words, nil
}

// parseWords reads one word per line. Windows editors put a byte order mark
// first, or save UTF-16, in which no word would ever match.
func parseWords(data []byte) ([]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, errors.New("the redaction words are not UTF-8 text")
	}
	var words []string
	for _, line := range strings.Split(string(data), "\n") {
		if word := strings.TrimSpace(line); len(word) >= 3 && !strings.HasPrefix(word, "#") {
			words = append(words, word)
		}
	}
	return words, nil
}

func scanEnvironmentFiles(seen map[string]struct{}, ignored map[string]struct{}) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	skipFiles := []string{"10-path", "10-hardware", "10-cargo", "10-unity", "30-ai"}
	envDir := filepath.Join(home, ".config", "environment.d")
	entries, _ := os.ReadDir(envDir)

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".conf") {
			continue
		}
		if hasPrefixAny(entry.Name(), skipFiles) {
			continue
		}

		fullPath := filepath.Join(envDir, entry.Name())
		f, err := os.Open(fullPath)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if _, v, ok := strings.Cut(line, "="); ok {
				val := strings.Trim(v, "\"' \t\r\n")
				addSecret(seen, val, ignored)
			}
		}
		_ = f.Close()
	}
}

func scanProcessEnvironment(seen map[string]struct{}, ignored map[string]struct{}) {
	sensitiveKeyIndicators := []string{
		"KEY", "SECRET", "TOKEN", "PASSWORD", "PASSWD", "AUTH", "CREDENTIAL", "APIKEY", "_PW", "COOKIE",
	}
	for _, env := range os.Environ() {
		k, v, ok := strings.Cut(env, "=")
		if !ok {
			continue
		}
		upperK := strings.ToUpper(k)
		for _, indicator := range sensitiveKeyIndicators {
			if strings.Contains(upperK, indicator) {
				addSecret(seen, strings.Trim(v, "\"' \t\r\n"), ignored)
				break
			}
		}
	}
}

func hasPrefixAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// addSecret records an environment value, and the password within it when it
// is a URL that carries one.
func addSecret(seen map[string]struct{}, val string, ignored map[string]struct{}) {
	if !isSecretCandidate(val, ignored) {
		return
	}
	seen[val] = struct{}{}
	if address, err := url.Parse(val); err == nil && address.User != nil {
		if password, ok := address.User.Password(); ok && len(password) >= 4 {
			seen[password] = struct{}{}
		}
	}
}

func isSecretCandidate(val string, ignored map[string]struct{}) bool {
	if len(val) < 4 {
		return false
	}
	if strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://") {
		// An address is only secret for the login or key it carries.
		address, err := url.Parse(val)
		return err != nil || address.User != nil || address.RawQuery != ""
	}
	if strings.HasPrefix(val, "/") && isPath(val) {
		return false
	}
	_, bad := ignored[strings.ToLower(val)]
	return !bad
}

// isPath tells a file path from a base64 value that starts with a slash: the
// file, or at least its directory, exists.
func isPath(val string) bool {
	if _, err := os.Lstat(val); err == nil {
		return true
	}
	dir := filepath.Dir(val)
	if dir == filepath.Dir(dir) {
		return false
	}
	_, err := os.Stat(dir)
	return err == nil
}

func buildGenericRedactionPatterns() []patternRule {
	return []patternRule{
		// Generic phone numbers (international, national mobile and landline)
		{
			re:   regexp.MustCompile(`(?:\+49[\s\-\/]*|0049[\s\-\/]*|\b0)(?:1[567][0-9]|2\d{1,3}|3\d{1,3}|4\d{1,3}|5\d{1,3}|6\d{1,3}|7\d{1,3}|8\d{1,3}|9\d{1,3})(?:[\s\-\/]?[0-9]){5,9}\b`),
			repl: "[REDACTED_PHONE]",
		},

		// Generic API tokens & credential formats
		{re: regexp.MustCompile(`\bsk-[a-zA-Z0-9_\-]{20,}\b`), repl: "[REDACTED_API_KEY]"},
		{re: regexp.MustCompile(`\bsk-ant-[a-zA-Z0-9_\-]{20,}\b`), repl: "[REDACTED_API_KEY]"},
		{re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[a-zA-Z0-9]{20,}\b`), repl: "[REDACTED_TOKEN]"},
		{re: regexp.MustCompile(`\bgithub_pat_[a-zA-Z0-9_]{20,}\b`), repl: "[REDACTED_TOKEN]"},
		{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\b`), repl: "[REDACTED_JWT]"},
		{re: regexp.MustCompile(`\b[M-Z][A-Za-z0-9_\-]{23,28}\.[A-Za-z0-9_\-]{6}\.[A-Za-z0-9_\-]{27,38}\b`), repl: "[REDACTED_DISCORD_TOKEN]"},
		{re: regexp.MustCompile(`\btskey-(?:auth|k)-[a-zA-Z0-9_\-]{20,}\b`), repl: "[REDACTED_KEY]"},
		{re: regexp.MustCompile(`\bxox[baprs]-[0-9]{10,}-[a-zA-Z0-9]{20,}\b`), repl: "[REDACTED_SLACK_TOKEN]"},

		// Inline passwords in logs/code: e.g. password = "...", pwd: "..."
		{
			re:   regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret)\s*[:=]\s*["']?([^\s"';,]{6,})["']?`),
			repl: "$1: \"[REDACTED_PASSWORD]\"",
		},

		// Emails (excluding standard public/mock domains)
		{
			re:   regexp.MustCompile(`\b[a-zA-Z0-9_.+-]+@[a-zA-Z0-9-]+\.[a-zA-Z0-9-.]+\b`),
			repl: "[REDACTED_EMAIL]",
		},
	}
}

// Redact sanitizes an arbitrary text string, replacing discovered secrets,
// generic API tokens, phone numbers, and credentials.
func (r *Redactor) Redact(text string) string {
	if r == nil || text == "" {
		return text
	}

	result := text

	// 1. Exact discovered secrets & user-configured words
	for _, secret := range r.secrets {
		if strings.Contains(result, secret) {
			result = strings.ReplaceAll(result, secret, "[REDACTED_SECRET]")
		}
	}

	// 2. Generic regex patterns
	for _, p := range r.patterns {
		if p.repl == "[REDACTED_EMAIL]" {
			result = p.re.ReplaceAllStringFunc(result, func(m string) string {
				lower := strings.ToLower(m)
				if strings.HasSuffix(lower, "@example.com") ||
					strings.HasSuffix(lower, "@domain.com") ||
					strings.HasSuffix(lower, "@qdrant.tech") ||
					strings.HasSuffix(lower, "@github.com") {
					return m
				}
				return p.repl
			})
			continue
		}
		result = p.re.ReplaceAllString(result, p.repl)
	}

	return result
}

// jsonString matches one string literal, escapes included.
var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// redactJSON redacts the strings of a JSON text as what they say rather than
// as they are written: escaped, a secret matches nothing, and a token after a
// line break seems to start with the letter of the \n before it. Everything
// around a changed string stays as it was.
func (r *Redactor) redactJSON(text string) string {
	if r == nil {
		return text
	}
	return jsonString.ReplaceAllStringFunc(text, func(literal string) string {
		var value string
		if json.Unmarshal([]byte(literal), &value) != nil {
			return literal
		}
		redacted := r.Redact(value)
		if redacted == value {
			return literal
		}
		return `"` + jsonEscaped(redacted) + `"`
	})
}
