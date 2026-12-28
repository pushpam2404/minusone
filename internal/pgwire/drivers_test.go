package pgwire

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The scripts in testdata run real drivers against the server. MINUSONE_DRIVERS
// names a directory with a Python virtualenv in venv (pip install
// 'psycopg[binary]' asyncpg) and node_modules (npm install pg). Keep it out of the
// repository:
//
//	python3 -m venv $DIR/venv && $DIR/venv/bin/pip install 'psycopg[binary]' asyncpg && npm install --prefix $DIR pg
func TestDrivers(t *testing.T) {
	dir := os.Getenv("MINUSONE_DRIVERS")
	for _, d := range []struct{ name, program, check, script string }{
		{"psycopg", filepath.Join(dir, "venv/bin/python"), "import psycopg", "testdata/psycopg_driver.py"},
		{"asyncpg", filepath.Join(dir, "venv/bin/python"), "import asyncpg", "testdata/asyncpg_driver.py"},
		{"node-pg", "node", "require('pg')", "testdata/node_driver.js"},
	} {
		t.Run(d.name, func(t *testing.T) {
			if dir == "" {
				t.Skip("MINUSONE_DRIVERS is not set")
			}
			env := append(os.Environ(), "NODE_PATH="+filepath.Join(dir, "node_modules"))
			flag := "-c"
			if d.program == "node" {
				flag = "-e"
			}
			check := exec.Command(d.program, flag, d.check)
			check.Env = env
			if out, err := check.CombinedOutput(); err != nil {
				t.Fatalf("%s is not installed: %v\n%s", d.name, err, out)
			}
			addr := start(t, Options{Password: "secret"})
			run := exec.Command(d.program, d.script)
			run.Env = append(env, "DATABASE_URL=postgres://app:secret@"+addr+"/minusone")
			if out, err := run.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

// psql.txt was read against the output of the same script on Postgres 17. Only
// the names of constraints differ.
func TestPsql(t *testing.T) {
	if out, _ := exec.Command("psql", "--version").Output(); !strings.Contains(string(out), " 17.") {
		t.Skip("needs psql 17, whose questions are the ones answered")
	}
	addr := start(t, Options{})
	got, err := exec.Command("psql", "-Xq", "postgres://app@"+addr+"/minusone", "-f", "testdata/psql.sql").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	want, err := os.ReadFile("testdata/psql.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("got\n%s", got)
	}
}
