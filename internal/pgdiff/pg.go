// Package pgdiff runs the same random SQL in minusone and in a throwaway
// Postgres and reports where the answers differ.
package pgdiff

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const port = "55433"

// server is a Postgres cluster that lives only as long as one comparison.
type server struct {
	dir, bin string
}

func command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PG") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	return cmd
}

func run(name string, args ...string) error {
	out, err := command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(name), err, out)
	}
	return nil
}

func start() (*server, error) {
	bin := "/opt/homebrew/opt/postgresql@17/bin"
	if _, err := os.Stat(bin); err != nil {
		path, err := exec.LookPath("initdb")
		if err != nil {
			return nil, err
		}
		bin = filepath.Dir(path)
	}
	// The default temp dir on macOS is too long for a unix socket path.
	dir, err := os.MkdirTemp("/tmp", "m1pg")
	if err != nil {
		return nil, err
	}
	s := &server{dir: dir, bin: bin}
	data := filepath.Join(dir, "data")
	err = run(filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres", "--auth=trust", "--locale=C", "--encoding=UTF8", "--no-sync")
	if err == nil {
		// Output goes to a log file, or CombinedOutput would wait for the server to exit.
		err = run(filepath.Join(bin, "pg_ctl"), "-D", data, "-w", "-l", filepath.Join(dir, "log"), "-o",
			"-p "+port+" -k "+dir+" -c listen_addresses= -c TimeZone=UTC -c fsync=off -c jit=off -c autovacuum=off", "start")
	}
	if err != nil {
		s.stop()
		return nil, err
	}
	return s, nil
}

func (s *server) stop() {
	_ = run(filepath.Join(s.bin, "pg_ctl"), "-D", filepath.Join(s.dir, "data"), "-m", "immediate", "-w", "stop")
	os.RemoveAll(s.dir)
}

// conn is one long-lived psql fed one statement at a time.
type conn struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

const (
	mark  = "@@done"
	sep   = "\x1f"
	nullS = `\N`
)

func (s *server) connect(database string) (*conn, error) {
	psql := filepath.Join(s.bin, "psql")
	base := []string{"-X", "-q", "-h", s.dir, "-p", port, "-U", "postgres"}
	if err := run(psql, append(base, "-d", "postgres", "-c", "create database "+database)...); err != nil {
		return nil, err
	}
	cmd := command(psql, append(base, "-d", database, "-A", "-t", "-F", sep, "-P", "null="+nullS)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &conn{cmd: cmd, in: in, out: bufio.NewReader(out)}, nil
}

func (c *conn) close() {
	c.in.Close()
	_ = c.cmd.Wait()
}

// pgError carries the SQLSTATE of a failed statement.
type pgError struct{ code, msg string }

func (e *pgError) Error() string { return e.code + " " + e.msg }

// exec runs one statement and returns its rows as fields.
func (c *conn) exec(stmt string) ([][]string, error) {
	if _, err := fmt.Fprintf(c.in, "%s;\n\\echo %s :SQLSTATE :LAST_ERROR_MESSAGE\n", stmt, mark); err != nil {
		return nil, err
	}
	var rows [][]string
	for {
		line, err := c.out.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("psql died: %w", err)
		}
		line = strings.TrimSuffix(line, "\n")
		status, done := strings.CutPrefix(line, mark+" ")
		if !done {
			rows = append(rows, strings.Split(line, sep))
			continue
		}
		code, msg, _ := strings.Cut(status, " ")
		if code != "00000" {
			return nil, &pgError{code, msg}
		}
		return rows, nil
	}
}
