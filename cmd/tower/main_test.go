package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

func run0(args []string, env map[string]string) (code int, out, errOut string) {
	var o, e bytes.Buffer
	code = run(context.Background(), args, func(k string) string { return env[k] }, &o, &e)
	return code, o.String(), e.String()
}

func TestCommandLine(t *testing.T) {
	if code, _, e := run0(nil, nil); code != 2 || !strings.Contains(e, "usage") {
		t.Errorf("no args: %d %q", code, e)
	}
	if code, _, e := run0([]string{"nope"}, nil); code != 2 || !strings.Contains(e, "unknown command") {
		t.Errorf("unknown: %d %q", code, e)
	}
	if code, o, _ := run0([]string{"version"}, nil); code != 0 || strings.TrimSpace(o) != "dev" {
		t.Errorf("version: %d %q", code, o)
	}
	if code, o, _ := run0([]string{"help"}, nil); code != 0 || !strings.Contains(o, "serve") {
		t.Errorf("help: %d", code)
	}
	if code, _, e := run0([]string{"serve"}, nil); code != 1 || !strings.Contains(e, "TOWER_DATABASE_URL") {
		t.Errorf("serve without config: %d %q", code, e)
	}
	if code, _, e := run0([]string{"migrate"}, nil); code != 1 || !strings.Contains(e, "TOWER_DATABASE_URL") {
		t.Errorf("migrate without a database: %d %q", code, e)
	}
	if code, _, e := run0([]string{"seed", "-as-of", "yesterday"}, nil); code != 1 || !strings.Contains(e, "-as-of") {
		t.Errorf("bad date: %d %q", code, e)
	}
	if code, _, e := run0([]string{"seed", "-people", "5"}, nil); code != 1 || !strings.Contains(e, "too few") {
		t.Errorf("too few people: %d %q", code, e)
	}
	if code, _, e := run0([]string{"seed", "-wat"}, nil); code != 1 || !strings.Contains(e, "flags:") {
		t.Errorf("bad flag: %d %q", code, e)
	}
	if code, _, e := run0([]string{"audit-verify"}, nil); code != 1 || !strings.Contains(e, "usage") {
		t.Errorf("audit-verify without org: %d %q", code, e)
	}
}

func TestSeedThenVerify(t *testing.T) {
	d := testdb.New(t)
	url := d.Pool().Config().ConnString()
	env := map[string]string{"TOWER_DATABASE_URL": url}

	code, out, e := run0([]string{"seed", "-people", "60", "-slug", "demo"}, env)
	if code != 0 || !strings.Contains(out, "created Kestrel Labs (demo): 17 units, 60 people") || !strings.Contains(out, "owner") {
		t.Fatalf("seed: %d\n%s\n%s", code, out, e)
	}
	if code, _, e := run0([]string{"seed", "-people", "60", "-slug", "demo"}, env); code != 1 {
		t.Errorf("seeding the same slug twice: %d %q", code, e)
	}
	if code, out, e := run0([]string{"seed", "-people", "60", "-slug", "demo", "-if-missing"}, env); code != 0 || !strings.Contains(out, "already exists") {
		t.Errorf("seeding with -if-missing: %d %q %q", code, out, e)
	}
	code, out, e = run0([]string{"audit-verify", "-org", "demo"}, env)
	if code != 0 || !strings.Contains(out, "intact") {
		t.Errorf("verify: %d %q %q", code, out, e)
	}
	if code, _, _ := run0([]string{"audit-verify", "-org", "nope"}, env); code != 1 {
		t.Errorf("verify of a missing org: %d", code)
	}
	if code, out, _ := run0([]string{"migrate"}, env); code != 0 || !strings.Contains(out, "up to date") {
		t.Errorf("migrate: %d %q", code, out)
	}
}
