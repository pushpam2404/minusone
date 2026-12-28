package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const killView = `select c.name, count(o.id) as orders, sum(o.amount) as total, min(o.amount) as least, max(o.amount) as most
	from customers c left join orders o on o.customer = c.id and o.paid group by c.name`

// TestKill follows a real Postgres under constant writes while the minusone
// process is killed with SIGKILL again and again. In the end the view must equal
// the same query in Postgres. It starts its own Postgres and removes it.
func TestKill(t *testing.T) {
	if _, err := exec.LookPath("initdb"); err != nil {
		t.Skip("needs initdb and psql")
	}
	dir, err := os.MkdirTemp("/tmp", "m1kill")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	command := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	pg := filepath.Join(dir, "pg")
	command("initdb", "-D", pg, "-U", "postgres", "--locale=C", "--encoding=UTF8", "-A", "trust")
	start := exec.Command("pg_ctl", "-D", pg, "-w", "-l", filepath.Join(dir, "pg.log"), "-o",
		"-p 55435 -k "+dir+" -c listen_addresses=127.0.0.1 -c wal_level=logical -c fsync=off -c TimeZone=UTC", "start")
	if err := start.Run(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec.Command("pg_ctl", "-D", pg, "-m", "immediate", "stop").Run() })
	const upstream = "postgres://postgres@127.0.0.1:55435/postgres"
	const here = "postgres://postgres@127.0.0.1:55436/postgres"
	psql := func(url, q string) string {
		t.Helper()
		return command("psql", "-XAtq", "-v", "ON_ERROR_STOP=1", url, "-c", q)
	}
	psql(upstream, `create table customers (id int primary key, name text not null);
		create table orders (id int primary key, customer int, amount numeric(10,2), paid boolean);
		insert into customers select i, 'customer ' || i % 40 from generate_series(1, 200) i;
		insert into orders select i, i % 220, i % 997 / 4.0, i % 3 > 0 from generate_series(1, 5000) i;
		create publication minusone for table customers, orders`)

	bin := filepath.Join(dir, "minusone")
	command("go", "build", "-o", bin, ".")
	var server *exec.Cmd
	serve := func() {
		server = exec.Command(bin, "serve", "-data", filepath.Join(dir, "data"), "-listen", "127.0.0.1:55436", "-follow", upstream)
		server.Stderr = os.Stderr
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { server.Process.Kill(); server.Wait() })
	wait := func(what, url, q, want string) {
		t.Helper()
		var out []byte
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			if out, _ = exec.Command("psql", "-XAtq", url, "-c", q).CombinedOutput(); strings.TrimSpace(string(out)) == want {
				return
			}
		}
		t.Fatalf("%s: still\n%.2000s\nwant\n%.2000s", what, out, want)
	}
	serve()
	wait("first copy", here, "select count(*) from orders", "5000")
	psql(here, "create materialized view sales as "+killView)

	stop := make(chan struct{})
	written := make(chan int)
	go func() {
		n := 0
		for ; ; n++ {
			select {
			case <-stop:
				written <- n
				return
			default:
			}
			id := 5001 + n
			q := fmt.Sprintf(`begin; insert into orders values (%d, %d, %d.25, true);
				update orders set amount = amount + 1, paid = not paid where id %% 500 = %d;
				delete from orders where id = %d; commit`, id, n%220, n%90, n%500, 1+n*3)
			if out, err := exec.Command("psql", "-XAtq", upstream, "-c", q).CombinedOutput(); err != nil {
				t.Errorf("upstream write: %v %s", err, out)
			}
		}
	}()
	rng := rand.New(rand.NewPCG(1, 1))
	const kills = 25
	for range kills {
		time.Sleep(time.Duration(100+rng.IntN(900)) * time.Millisecond)
		server.Process.Kill()
		server.Wait()
		serve()
	}
	close(stop)
	n := <-written
	order := " order by name"
	want := psql(upstream, killView+order)
	wait("the view after the kills", here, "select * from sales"+order, want)
	wait("the table after the kills", here, "select * from orders order by id", psql(upstream, "select * from orders order by id"))
	t.Logf("%d kills during %d upstream transactions, and the view equals Postgres", kills, n)
}
