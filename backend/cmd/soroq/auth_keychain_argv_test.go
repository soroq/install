package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// stubKeychainSecurityCommand replaces `security` with a shell script and records the argv it was
// asked for. The script receives what the CLI writes to the command's stdin.
func stubKeychainSecurityCommand(t *testing.T, script string) *[]string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the keychain store is macOS-only and the stub needs /bin/sh")
	}
	var argv []string
	old := keychainSecurityCommand
	keychainSecurityCommand = func(args ...string) *exec.Cmd {
		argv = append([]string{"security"}, args...)
		return exec.Command("/bin/sh", "-c", script)
	}
	t.Cleanup(func() { keychainSecurityCommand = old })
	return &argv
}

// THE DEFECT: the bearer token was an argument of `security add-generic-password -w <token>`, readable
// by every local user through `ps`. It must reach `security` on stdin and nowhere else.
func TestKeychainStoreKeepsTheTokenOutOfArgv(t *testing.T) {
	const token = "soroq_cli_S3cr3t-Token.Value_0123456789="
	stdinPath := filepath.Join(t.TempDir(), "stdin")
	argv := stubKeychainSecurityCommand(t, "cat > '"+stdinPath+"'")

	if err := defaultKeychainStoreToken("https://api.example.test/", token); err != nil {
		t.Fatalf("store: %v", err)
	}
	if strings.Join(*argv, " ") != "security -i" {
		t.Fatalf("argv = %q, want exactly `security -i`", *argv)
	}
	for _, arg := range *argv {
		if strings.Contains(arg, token) {
			t.Fatalf("the token is in the process arguments: %q", *argv)
		}
	}
	stdin, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatal(err)
	}
	want := `add-generic-password -U -a soroq -s "soroq-cli-token:https://api.example.test" -w "` + token + `"` + "\n"
	if string(stdin) != want {
		t.Fatalf("stdin = %q\nwant    %q", stdin, want)
	}
}

// A keychain failure is reported without the token, so the caller's 0600-file fallback can log it.
func TestKeychainStoreFailureNeverEchoesTheToken(t *testing.T) {
	const token = "soroq_cli_S3cr3t-Token"
	stubKeychainSecurityCommand(t, "cat; echo 'security: keychain is locked' >&2; exit 36")
	err := defaultKeychainStoreToken("https://api.example.test", token)
	if err == nil || !strings.Contains(err.Error(), "keychain is locked") {
		t.Fatalf("the keychain's own error must be reported, got %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("the error echoes the token: %v", err)
	}
}

// A value `security` would re-interpret is never written to its stdin; the caller then stores the
// token in the 0600 config file instead.
func TestKeychainStoreRefusesValuesItsParserWouldRewrite(t *testing.T) {
	stdinPath := filepath.Join(t.TempDir(), "stdin")
	stubKeychainSecurityCommand(t, "cat > '"+stdinPath+"'")
	for _, token := range []string{"", `tok"en`, `tok\en`, "tok'en", "tok\nadd-generic-password", "tök"} {
		if err := defaultKeychainStoreToken("https://api.example.test", token); err == nil {
			t.Errorf("token %q must not be passed to security", token)
		}
	}
	if _, err := os.Stat(stdinPath); !os.IsNotExist(err) {
		t.Fatal("security was run for a value that must be refused")
	}
}

func TestCLITokenFallsBackToThe0600FileWhenTheKeychainRefuses(t *testing.T) {
	stubKeychainSecurityCommand(t, "cat >/dev/null; exit 1")
	prevAvailable, prevStore := keychainAvailableFn, keychainStoreFn
	keychainAvailableFn, keychainStoreFn = func() bool { return true }, defaultKeychainStoreToken
	t.Cleanup(func() { keychainAvailableFn, keychainStoreFn = prevAvailable, prevStore })

	configPath := filepath.Join(t.TempDir(), "config.json")
	inKeychain, err := storeCLIToken(configPath, "https://api.example.test", "dev@example.test", nil, "soroq_cli_fallback")
	if err != nil || inKeychain {
		t.Fatalf("store: inKeychain=%v err=%v", inKeychain, err)
	}
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("fallback token file mode = %v, want 0600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(configPath)
	if !strings.Contains(string(raw), "soroq_cli_fallback") {
		t.Fatal("the fallback file must hold the token when the keychain did not take it")
	}
}
