package memory

import (
	"reflect"
	"strings"
	"testing"
)

func TestSecretRulesDetectionAndControls(t *testing.T) {
	// Test fixtures constructed dynamically where convenient to stay readable.
	pemHeader := "-----BEGIN RSA PRIVATE KEY-----"
	pemFull := "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIP0FakeTestMaterialOnlyNotARealKey00000000\n-----END EC PRIVATE KEY-----"
	awsAccess := "AKIA" + "IOSFODNN7EXAMPLE"
	awsSession := "ASIA" + "IOSFODNN7EXAMPLE"
	gcpKey := "AIza" + "SyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe"
	azureKey := "DefaultEndpointsProtocol=https;AccountName=demo;AccountKey=" + strings.Repeat("Ab3+", 11) + "==;EndpointSuffix=core.windows.net"
	openaiKey := "sk-" + "proj-AbCdEf1234567890GhIjKlMnOpQrSt"
	anthropicKey := "sk-ant-" + "api03-AbCdEf1234567890GhIjKlMnOpQr"
	githubClassic := "ghp_" + "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"
	githubFine := "github_pat_" + "11ABCDEFG0_aBcDeFgHiJkLmNoPqRsTuVw"
	gitlabPAT := "glpat-" + "AbCdEfGhIjKlMnOpQrSt12"
	jwtToken := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	bearerToken := "Authorization: Bearer " + "qR7vX2mK9pL4nW8cT1yB6fH3jD5zA0sE"
	uriCred := "postgres://appuser:S3cr3tPass@db.internal:5432/prod"
	highEntropy := "api_key = \"Zp9kQ2mX7vL4nR8wT1yC6bF3hJ\""

	cases := []struct {
		name     string
		text     string
		wantRule string
	}{
		{name: "pem_header", text: pemHeader, wantRule: "pem_private_key"},
		{name: "pem_full_block", text: pemFull, wantRule: "pem_private_key"},
		{name: "aws_akia", text: "AWS_ACCESS_KEY_ID=" + awsAccess, wantRule: "aws_access_key"},
		{name: "aws_asia", text: "AWS_ACCESS_KEY_ID=" + awsSession, wantRule: "aws_access_key"},
		{name: "gcp_api_key", text: "key=" + gcpKey, wantRule: "gcp_api_key"},
		{name: "azure_storage_key", text: azureKey, wantRule: "azure_storage_key"},
		{name: "openai_api_key", text: "OPENAI_API_KEY=" + openaiKey, wantRule: "openai_api_key"},
		{name: "anthropic_api_key_priority", text: "ANTHROPIC_API_KEY=" + anthropicKey, wantRule: "anthropic_api_key"},
		{name: "github_pat_classic", text: githubClassic, wantRule: "github_pat"},
		{name: "github_pat_fine", text: githubFine, wantRule: "github_pat"},
		{name: "gitlab_pat", text: gitlabPAT, wantRule: "gitlab_pat"},
		{name: "jwt_token", text: "jwt=" + jwtToken, wantRule: "jwt_token"},
		{name: "jwt_inside_bearer_prefers_jwt", text: "Authorization: Bearer " + jwtToken, wantRule: "jwt_token"},
		{name: "bearer_token", text: bearerToken, wantRule: "bearer_token"},
		{name: "uri_credential", text: "DATABASE_URL=" + uriCred, wantRule: "uri_credential"},
		{name: "high_entropy_assignment", text: highEntropy, wantRule: "high_entropy_secret"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches := ScanSecrets(map[string]string{"value": tc.text}, false, nil)
			want := []SecretMatch{{RuleID: tc.wantRule, Field: "value"}}
			if !reflect.DeepEqual(matches, want) {
				t.Fatalf("ScanSecrets(%q) = %+v, want %+v", tc.name, matches, want)
			}
		})
	}
}

func TestSecretNegativeControls(t *testing.T) {
	harmless := map[string]string{
		"build_cmd":     "CGO_ENABLED=0 go build -o upi ./cmd/upi",
		"git_sha":       "commit=0123456789abcdef0123456789abcdef01234567",
		"sha256_assign": "token=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"url_no_pass":   "https://github.com/Raltay-lab/microPi-Plugins",
		"url_with_port": "http://localhost:8080/api/v1/health",
		"ssh_url":       "ssh://git@github.com/Raltay-lab/microPi-Plugins.git",
		"env_var_name":  "Use OPENAI_API_KEY and AWS_ACCESS_KEY_ID from the shell environment",
		"placeholder":   "api_key = your_api_key_here_please",
		"placeholder2":  "secret = ReplaceMeWithYourActualSecret123",
		"repeated":      "token = aaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"file_path":     "secret = /etc/ssl/certs/caBundleCert2026File",
		"rel_path":      "token = ./config/credentials/ProductionFile2026",
		"short_bearer":  "Authorization: Bearer short",
		"public_ip":     "DNS resolver is 8.8.8.8 and 1.1.1.1",
		"fake_ipv4":     "Version 172.32.0.1 and 192.169.1.1 and 10.0.0.256",
		"public_ipv6":   "Docs address 2001:db8::1 and loopback ::1",
		"version_dots":  "Released v1.10.0.1 yesterday",
	}

	if matches := ScanSecrets(harmless, false, nil); len(matches) != 0 {
		t.Fatalf("expected no secret matches on harmless inputs, got %+v", matches)
	}
	if matches := ScanSecrets(harmless, true, nil); len(matches) != 0 {
		t.Fatalf("expected no PII/secret matches on harmless inputs, got %+v", matches)
	}
}

func TestSecretPIIRulesOptIn(t *testing.T) {
	piiFields := map[string]string{
		"email":   "contact alice@acme.io for access",
		"mailto":  "mailto:bob@acme.io",
		"ipv4_10": "db at 10.0.12.5:5432",
		"ipv4_72": "cache at 172.16.0.9",
		"ipv4_92": "router at 192.168.1.42",
		"ipv6_fd": "node fd12:3456:789a::1",
		"ipv6_fc": "ula fc00::1",
		"ipv6_fe": "link fe80::1%eth0",
		"ssh_cmd": "run ssh alice@bastion.internal",
		"ssh_cfg": "HostName prod-bastion.internal",
	}

	if matches := ScanSecrets(piiFields, false, nil); len(matches) != 0 {
		t.Fatalf("expected PII rules off by default, got %+v", matches)
	}

	matches := ScanSecrets(piiFields, true, nil)
	want := []SecretMatch{
		{RuleID: "pii_email", Field: "email"},
		{RuleID: "pii_private_ipv4", Field: "ipv4_10"},
		{RuleID: "pii_private_ipv4", Field: "ipv4_72"},
		{RuleID: "pii_private_ipv4", Field: "ipv4_92"},
		{RuleID: "pii_private_ipv6", Field: "ipv6_fc"},
		{RuleID: "pii_private_ipv6", Field: "ipv6_fd"},
		{RuleID: "pii_private_ipv6", Field: "ipv6_fe"},
		{RuleID: "pii_email", Field: "mailto"},
		{RuleID: "pii_ssh_host", Field: "ssh_cfg"},
		{RuleID: "pii_ssh_host", Field: "ssh_cmd"},
	}
	if !reflect.DeepEqual(matches, want) {
		t.Fatalf("ScanSecrets(includePII=true) = %+v, want %+v", matches, want)
	}
}

func TestSecretAllowlist(t *testing.T) {
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	anthropicKey := "sk-ant-" + "api03-AbCdEf1234567890GhIjKlMnOpQr"
	fields := map[string]string{
		"a": "key=" + awsKey,
		"b": "key=" + anthropicKey,
	}

	// Allowlist should be trimmed and case-insensitive.
	matches := ScanSecrets(fields, false, []string{"  AWS_ACCESS_KEY  "})
	want := []SecretMatch{{RuleID: "anthropic_api_key", Field: "b"}}
	if !reflect.DeepEqual(matches, want) {
		t.Fatalf("allowlisted aws_access_key: got %+v, want %+v", matches, want)
	}

	// Allowlisting anthropic_api_key must not fall through to openai_api_key.
	matches = ScanSecrets(map[string]string{"b": fields["b"]}, false, []string{"anthropic_api_key"})
	if len(matches) != 0 {
		t.Fatalf("expected anthropic_api_key to be skipped cleanly, got %+v", matches)
	}
}

func TestSecretRedactModeAndIdempotency(t *testing.T) {
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	anthropicKey := "sk-ant-" + "api03-AbCdEf1234567890GhIjKlMnOpQr"
	pemBody := "MHcCAQEEIP0FakeTestMaterialOnlyNotARealKey00000000"
	pemFull := "-----BEGIN EC PRIVATE KEY-----\n" + pemBody + "\n-----END EC PRIVATE KEY-----"
	highEntropy := "Zp9kQ2mX7vL4nR8wT1yC6bF3hJ"

	text := "before " + awsKey + " mid " + anthropicKey + " api_key=\"" + highEntropy + "\"\n" +
		pemFull + "\nHostName bastion.internal\nafter"

	redacted, ruleIDs := RedactSecrets(text, true, nil)
	wantRules := []string{"anthropic_api_key", "aws_access_key", "high_entropy_secret", "pem_private_key", "pii_ssh_host"}
	if !reflect.DeepEqual(ruleIDs, wantRules) {
		t.Fatalf("RedactSecrets ruleIDs = %v, want %v", ruleIDs, wantRules)
	}

	for _, secret := range []string{awsKey, anthropicKey, pemBody, highEntropy, "bastion.internal"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redacted output leaked secret material: %s", redacted)
		}
	}
	for _, wantText := range []string{
		"before [REDACTED:aws_access_key] mid [REDACTED:anthropic_api_key]",
		`api_key="[REDACTED:high_entropy_secret]"`,
		"[REDACTED:pem_private_key]",
		"[REDACTED:pii_ssh_host]",
		"after",
	} {
		if !strings.Contains(redacted, wantText) {
			t.Fatalf("redacted output missing %q: %s", wantText, redacted)
		}
	}

	// Re-scanning and re-redacting must be idempotent.
	rescanMatches := ScanSecrets(map[string]string{"value": redacted}, true, nil)
	if len(rescanMatches) != 0 {
		t.Fatalf("expected 0 matches on redacted output, got %+v", rescanMatches)
	}
	redactedAgain, rulesAgain := RedactSecrets(redacted, true, nil)
	if redactedAgain != redacted || len(rulesAgain) != 0 {
		t.Fatalf("RedactSecrets not idempotent: rules=%v text=%q", rulesAgain, redactedAgain)
	}

	// Also verify "HostName [REDACTED:pii_ssh_host]" does not double-redact.
	existing := "HostName [REDACTED:pii_ssh_host]"
	got, rules := RedactSecrets(existing, true, nil)
	if got != existing || len(rules) != 0 {
		t.Fatalf("expected existing HostName placeholder to stay intact, got %q rules=%v", got, rules)
	}
}

func TestSecretApplyGuardModes(t *testing.T) {
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	uriCred := "postgres://user:pass123@db.internal:5432/app"
	fields := map[string]string{
		"value":    "use " + awsKey,
		"evidence": "dsn=" + uriCred,
		"subject":  "database config",
	}

	// Off mode passes inputs unchanged.
	sanitized, ruleIDs, matchFields, blocked := ApplySecretGuard(fields, "off", false, nil)
	if blocked || len(ruleIDs) != 0 || len(matchFields) != 0 {
		t.Fatalf("off mode unexpected flags: blocked=%v rules=%v fields=%v", blocked, ruleIDs, matchFields)
	}
	if !reflect.DeepEqual(sanitized, fields) {
		t.Fatalf("off mode mutated fields: got %+v, want %+v", sanitized, fields)
	}

	// Block mode (and default empty mode) blocks with sorted deterministic metadata and no secret text.
	for _, mode := range []string{"block", ""} {
		sanitized, ruleIDs, matchFields, blocked = ApplySecretGuard(fields, mode, false, nil)
		if !blocked || sanitized != nil {
			t.Fatalf("mode %q: expected blocked=true and sanitized=nil, got blocked=%v sanitized=%+v", mode, blocked, sanitized)
		}
		wantRules := []string{"aws_access_key", "uri_credential"}
		wantFields := []string{"evidence", "value"}
		if !reflect.DeepEqual(ruleIDs, wantRules) {
			t.Fatalf("mode %q: ruleIDs = %v, want %v", mode, ruleIDs, wantRules)
		}
		if !reflect.DeepEqual(matchFields, wantFields) {
			t.Fatalf("mode %q: matchFields = %v, want %v", mode, matchFields, wantFields)
		}
		for _, r := range ruleIDs {
			if strings.Contains(r, awsKey) || strings.Contains(r, "pass123") {
				t.Fatalf("ruleID leaked secret: %q", r)
			}
		}
	}

	// Redact mode returns a sanitized copy without mutating the caller's map.
	sanitized, ruleIDs, matchFields, blocked = ApplySecretGuard(fields, "redact", false, nil)
	if blocked {
		t.Fatalf("redact mode should not block")
	}
	if fields["value"] != "use "+awsKey {
		t.Fatalf("redact mode mutated input map")
	}
	if sanitized["value"] != "use [REDACTED:aws_access_key]" {
		t.Fatalf("unexpected sanitized value: %q", sanitized["value"])
	}
	if sanitized["evidence"] != "dsn=[REDACTED:uri_credential]/app" {
		t.Fatalf("unexpected sanitized evidence: %q", sanitized["evidence"])
	}
	if sanitized["subject"] != "database config" {
		t.Fatalf("clean field altered: %q", sanitized["subject"])
	}
	if !reflect.DeepEqual(ruleIDs, []string{"aws_access_key", "uri_credential"}) {
		t.Fatalf("redact ruleIDs = %v", ruleIDs)
	}
	if !reflect.DeepEqual(matchFields, []string{"evidence", "value"}) {
		t.Fatalf("redact matchFields = %v", matchFields)
	}
}

func TestSecretHighEntropyThreshold(t *testing.T) {
	// Pure SHA-256 hex digest is 64 chars with 2 char classes and entropy <= 4.0 bits/char.
	sha256 := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if e := shannonEntropy(sha256); e > 4.0 {
		t.Fatalf("expected SHA-256 entropy <= 4.0, got %f", e)
	}
	if got := ScanSecrets(map[string]string{"v": "secret=" + sha256}, false, nil); len(got) != 0 {
		t.Fatalf("expected SHA-256 digest not to trigger, got %+v", got)
	}

	// Low-entropy placeholder must be rejected.
	if got := ScanSecrets(map[string]string{"v": "password=my_simple_password_value"}, false, nil); len(got) != 0 {
		t.Fatalf("expected low-entropy password placeholder not to trigger, got %+v", got)
	}

	// High-entropy mixed-class credential in assignment context must trigger.
	realish := "Zp9kQ2mX7vL4nR8wT1yC6bF3hJ"
	if e := shannonEntropy(realish); e < minHighEntropyBits {
		t.Fatalf("test fixture entropy too low: %f", e)
	}
	got := ScanSecrets(map[string]string{"v": "client_secret: " + realish}, false, nil)
	want := []SecretMatch{{RuleID: "high_entropy_secret", Field: "v"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected high-entropy secret hit, got %+v", got)
	}

	// High-entropy string without secret assignment context must not trigger.
	if got := ScanSecrets(map[string]string{"v": "identifier = " + realish}, false, nil); len(got) != 0 {
		t.Fatalf("expected non-secret assignment not to trigger, got %+v", got)
	}
}
