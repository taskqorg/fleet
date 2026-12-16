package main

import (
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A private MySQL fixture catches option precedence changes that let the administrator's login
// override the grant, and verifies that the read probe still rejects a real INSERT grant.
func TestFleetProvisionMySQLReadRecipe(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	mysql, clientErr := osexec.LookPath("mysql")
	mysqld, serverErr := osexec.LookPath("mysqld")
	if clientErr != nil || serverErr != nil {
		t.Skip("requires local mysql and mysqld")
	}
	dir, err := os.MkdirTemp("/tmp", "fmysql-") // keep the socket path short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "mysql.sock")
	data := filepath.Join(dir, "data")
	write := func(name, contents string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) {
		t.Helper()
		cmd := osexec.Command(name, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", filepath.Base(name), err, out)
		}
	}
	server := []string{"--no-defaults", "--datadir=" + data, "--skip-networking", "--mysqlx=OFF", "--secure-file-priv=NULL",
		"--socket=" + socket, "--pid-file=" + filepath.Join(dir, "mysql.pid"), "--log-error=" + filepath.Join(dir, "mysql.log")}
	if os.Geteuid() == 0 {
		server = append(server, "--user=root")
	}
	run(mysqld, append(server, "--initialize-insecure")...)
	run(mysqld, append(server, "--daemonize")...)
	admin := func(sql string) *osexec.Cmd {
		cmd := osexec.Command(mysql, "--no-defaults", "--protocol=SOCKET", "--socket="+socket, "-u", "root", "-e", sql)
		cmd.Env = append(os.Environ(), "MYSQL_TEST_LOGIN_FILE=/dev/null")
		return cmd
	}
	t.Cleanup(func() {
		if out, err := admin("SHUTDOWN").CombinedOutput(); err != nil {
			t.Errorf("stop MySQL fixture: %v\n%s", err, out)
		}
	})
	if out, err := admin(`CREATE DATABASE app;
		CREATE TABLE app.items(id INT NOT NULL);
		CREATE TABLE app.derived(id INT, calculated INT GENERATED ALWAYS AS (id+1) STORED);
		CREATE USER 'fleet_app_abc123'@'localhost' IDENTIFIED BY 'fixtureOnly0123456789abcd';
		GRANT SELECT ON app.* TO 'fleet_app_abc123'@'localhost';`).CombinedOutput(); err != nil {
		t.Fatalf("seed MySQL fixture: %v\n%s", err, out)
	}
	// Preserve option order and credential handling in the real client. Only the
	// transport is redirected to the private socket instead of the host's port 3306.
	write("mysql", fmt.Sprintf("#!/bin/bash\nexec %q \"$@\" --host=localhost --protocol=SOCKET --socket=%q\n", mysql, socket), 0o755)
	recipe := func(command string) (string, error) {
		cmd := osexec.Command("bash", "fleet-provision.sh")
		cmd.Env = append(os.Environ(), "HOME="+dir, "TMPDIR="+dir, "PATH="+dir+":"+os.Getenv("PATH"),
			"SSH_ORIGINAL_COMMAND="+command)
		cmd.Stdin = strings.NewReader("fixtureOnly0123456789abcd\n")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// The fallback administrative login must still be root if its home options name the grant user.
	if f, err := os.Open("/etc/mysql/debian.cnf"); err == nil {
		_ = f.Close() // The host's private maintenance account cannot be used in this fixture.
	} else {
		write(".my.cnf", "[client]\nuser=fleet_app_abc123\n", 0o600)
		if out, err := recipe("mysql-databases"); err != nil || !strings.Contains(out, "database app") {
			t.Errorf("mysql-databases with a grant user in .my.cnf: %v\n%s", err, out)
		}
	}
	write(".my.cnf", "[client]\nuser=root\npassword=\n", 0o600)
	type probeCase struct{ input, table string }
	cases := []probeCase{{"items", "items"}, {"derived", "derived"}, {"*", "derived"}}
	probe := func(input string) (string, error) {
		return recipe("probe-mysql fleet_app_abc123 app " + input + " read")
	}
	for _, tc := range cases {
		if out, err := probe(tc.input); err != nil || !strings.Contains(out, "write refused app."+tc.table) {
			t.Errorf("probe-mysql %s with root .my.cnf: %v\n%s", tc.input, err, out)
		}
	}
	if out, err := admin("GRANT INSERT ON app.* TO 'fleet_app_abc123'@'localhost'").CombinedOutput(); err != nil {
		t.Fatalf("add INSERT privilege: %v\n%s", err, out)
	}
	for _, tc := range cases {
		if out, err := probe(tc.input); err == nil || !strings.Contains(out, "fleet_app_abc123 may write app."+tc.table) {
			t.Errorf("probe-mysql accepted a writable grant on %s as read-only: %v\n%s", tc.input, err, out)
		}
	}
}
