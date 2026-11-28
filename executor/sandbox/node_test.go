package sandbox

import (
	"reflect"
	"strings"
	"testing"

	"github.com/vanclief/agent-composer/executor"
)

func TestQuoteSurvivesTheShell(t *testing.T) {
	cases := map[string]string{
		"plain":        "'plain'",
		"with space":   "'with space'",
		"it's":         `'it'\''s'`,
		`$HOME "x" \n`: `'$HOME "x" \n'`,
	}
	for in, want := range cases {
		got := quote(in)
		if got != want {
			t.Errorf("quote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestMsbCommandPrefixesTheNodePath(t *testing.T) {
	got := msbCommand([]string{"stop", "demo"})
	want := `PATH="$HOME/.local/bin:$HOME/.microsandbox/bin:$PATH" msb 'stop' 'demo'`
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestSecretsTravelOnStdinNotTheCommandLine(t *testing.T) {
	secrets := []Secret{{Name: "GITHUB_TOKEN", Value: "ghp_secret", Hosts: []string{"github.com"}}}
	spec := Spec{Name: "demo", Secrets: secrets}
	err := spec.validate(maxCPUs)
	if err != nil {
		t.Fatal(err)
	}

	remote := msbWithSecrets(createArgs(spec))
	if strings.Contains(remote, "ghp_secret") {
		t.Fatalf("secret value on the command line: %s", remote)
	}
	if !strings.Contains(remote, `'--secret' 'GITHUB_TOKEN@github.com'`) {
		t.Fatalf("secret reference missing: %s", remote)
	}
	if !strings.HasPrefix(remote, "sh -c '") || !strings.Contains(remote, `export "$line"`) {
		t.Fatalf("stdin is not exported before msb: %s", remote)
	}

	lines := string(secretLines(secrets))
	if lines != "GITHUB_TOKEN=ghp_secret\n" {
		t.Fatalf("stdin = %q", lines)
	}
}

func TestSpecValidateForANodeIgnoresThisHostsCores(t *testing.T) {
	spec := Spec{Name: "big", CPUs: 200}
	err := spec.validate(maxCPUs)
	if err != nil {
		t.Fatalf("200 cpus refused for a node: %v", err)
	}

	err = spec.validate(8)
	if err == nil {
		t.Fatal("200 cpus accepted for an 8-core host")
	}
}

func TestExecArgs(t *testing.T) {
	cmd := executor.Command{Name: "git", Args: []string{"clone", "x"}, Dir: "/home/agent", User: "root", Env: map[string]string{"B": "2", "A": "1"}}
	got := execArgs("demo", cmd)
	want := []string{"exec", "--no-tty", "-w", "/home/agent", "-u", "root", "-e", "A=1", "-e", "B=2", "--no-stdin", "demo", "--", "git", "clone", "x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}

	cmd = executor.Command{Name: "cat", Stdin: []byte("data")}
	got = execArgs("demo", cmd)
	want = []string{"exec", "--no-tty", "demo", "--", "cat"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("with stdin: got %v\nwant %v", got, want)
	}
}

func TestTerminalArgs(t *testing.T) {
	cmd := executor.Command{Name: "agc", Args: []string{"agent", "run"}, Dir: "/home/agent/repo"}
	got := terminalArgs("demo", cmd)
	want := []string{"exec", "--detach", "--tty", "-w", "/home/agent/repo", "-e", "TERM=xterm-256color", "demo", "--", "agc", "agent", "run"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

func TestParseInfosReadsArraysAndWrappedLists(t *testing.T) {
	cases := map[string]string{
		"array":   `[{"name":"demo","image":"agc-agent","status":"Running"},{"name":"old","state":"stopped"}]`,
		"wrapped": `{"sandboxes":[{"name":"demo","image":"agc-agent","status":{"Running":{}}},{"name":"old","status":"Stopped"}]}`,
	}
	for label, data := range cases {
		infos, err := parseInfos([]byte(data))
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if len(infos) != 2 || infos[0].Name != "demo" || infos[0].Status != "running" || infos[1].Status != "stopped" {
			t.Fatalf("%s: %+v", label, infos)
		}
	}

	infos, err := parseInfos([]byte(""))
	if err != nil || len(infos) != 0 {
		t.Fatalf("empty output: %v %v", infos, err)
	}

	_, err = parseInfos([]byte(`[{"status":"running"}]`))
	if err == nil {
		t.Fatal("an entry without a name was accepted")
	}
}
