//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	mysqlrepo "github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	driver "github.com/go-sql-driver/mysql"
)

// The child serves the same limits the in-process HTTP test uses.
const (
	personalChildRequests = 4
	personalChildRows     = 6
)

// personalBudgetChildMain runs inside the re-executed test binary: it wires the
// production router over a real loopback socket on the shared metadata database
// and serves until it is killed. Two such processes, started one after the
// other against the same database, are what make the restart evidence real.
func personalBudgetChildMain(readyPath string) int {
	db, err := sql.Open("mysql", os.Getenv("CH_PERSONAL_BUDGET_DSN"))
	if err != nil {
		return 2
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return 3
	}
	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true})
	parts.QueryExecutionService.WithPersonalQueryBudget(mysqlrepo.NewPersonalQueryBudget(db, personalChildRequests, personalChildRows))
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 4
	}
	if err := os.WriteFile(readyPath, []byte(strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)), 0o600); err != nil {
		return 5
	}
	if err := (&http.Server{Handler: api.NewRouter(deps)}).Serve(ln); err != nil && err != http.ErrServerClosed {
		return 6
	}
	return 0
}

// personalBudgetDSN pins the DB-session clock so both server processes count
// into the same admission window regardless of wall-clock drift.
func personalBudgetDSN(t *testing.T) string {
	t.Helper()
	cfg, err := driver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal("fixture DSN unavailable")
	}
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["timestamp"] = "1800000010"
	return cfg.FormatDSN()
}

// startBudgetChild launches one server process and waits for its socket. The
// child's stderr is kept so a refusal can be traced to the server-side error
// instead of being reported as an opaque status.
func startBudgetChild(t *testing.T, dsn string) (string, func()) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ready := filepath.Join(dir, "budget-child-ready")
	logPath := filepath.Join(dir, "budget-child.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	cmd := exec.Command(self, "-test.run=^TestPersonalBudgetAcrossServerProcesses$")
	cmd.Env = append(os.Environ(), "CH_PERSONAL_BUDGET_CHILD="+ready, "CH_PERSONAL_BUDGET_DSN="+dsn)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	budgetChildLog = logPath
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(stop)
	var port string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if data, err := os.ReadFile(ready); err == nil && len(data) > 0 {
			port = string(data)
			break
		}
	}
	if port == "" {
		stop()
		t.Fatalf("budget child never became ready: %s", budgetChildTail())
	}
	return "http://127.0.0.1:" + port, stop
}

// recentExecutionEvidence renders the newest persisted executions for a target
// so a failed request can be traced to the terminal outcome it recorded.
func recentExecutionEvidence(db *sql.DB, target uint64) string {
	rows, err := db.Query(`SELECT id,status,row_count,error_code,error_message FROM query_executions
		WHERE target_resource_id=? ORDER BY id DESC LIMIT 6`, target)
	if err != nil {
		return "(evidence unavailable)"
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id uint64
		var status, code, msg string
		var rc int
		if rows.Scan(&id, &status, &rc, &code, &msg) == nil {
			out = append(out, fmt.Sprintf("id=%d status=%s rows=%d code=%s msg=%s", id, status, rc, code, msg))
		}
	}
	return strings.Join(out, "\n")
}

var budgetChildLog string

func budgetChildTail() string {
	data, err := os.ReadFile(budgetChildLog)
	if err != nil {
		return "(no child log)"
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	return strings.Join(lines, "\n")
}

func budgetChildCall(t *testing.T, method, url, token, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("child request %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

// TestPersonalBudgetAcrossServerProcesses proves the per-owner budget is
// enforced by the database rather than by one process's memory: concurrent real
// HTTP requests from two owners and three tokens, then a killed server process
// and a fresh one in the same window, then a charge-to-execution reconciliation.
func TestPersonalBudgetAcrossServerProcesses(t *testing.T) {
	_, target, db := setupQuerySandboxTarget(t)
	dsn := personalBudgetDSN(t)
	actors := map[string]string{}
	var ownerIDs []any
	for _, email := range []string{"proc-alice@example.invalid", "proc-bob@example.invalid"} {
		id := insertAuthzTestUser(t, db, email, "editor")
		t.Cleanup(func() { deleteAuthzTestUser(t, db, id) })
		actors[email] = email
		ownerIDs = append(ownerIDs, id)
	}
	base, stop := startBudgetChild(t, dsn)
	session := func(email string) string {
		t.Helper()
		code, body := budgetChildCall(t, "POST", base+"/auth/login", "", fmt.Sprintf(`{"email":%q,"password":"secret123"}`, email))
		var out struct {
			Token string `json:"token"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Token == "" {
			t.Fatalf("child login %s: HTTP %d", email, code)
		}
		return out.Token
	}
	issue := func(session, name string) string {
		t.Helper()
		code, body := budgetChildCall(t, "POST", base+"/me/machine-principals", session, fmt.Sprintf(`{"name":%q}`, name))
		var out struct {
			Secret string `json:"secret"`
		}
		if code != http.StatusCreated || json.Unmarshal(body, &out) != nil || out.Secret == "" {
			t.Fatalf("child issue %s: HTTP %d", name, code)
		}
		return out.Secret
	}
	aliceSession, bobSession := session(actors["proc-alice@example.invalid"]), session(actors["proc-bob@example.invalid"])
	tokens := []string{issue(aliceSession, "proc alice one"), issue(aliceSession, "proc alice two"), issue(bobSession, "proc bob one")}

	// One owner, two tokens, six concurrent requests: the person's four-call
	// window is shared across their credentials, not per token.
	run := func(token string) (int, string) {
		code, body := budgetChildCall(t, "POST", fmt.Sprintf("%s/query-targets/%d/execute", base, target), token,
			`{"statement":"select id from qe_sandbox_fixtures where id=1","maxRows":1}`)
		return code, string(body)
	}
	var wg sync.WaitGroup
	type outcome struct {
		code int
		body string
	}
	codes := make(chan outcome, 8)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			code, body := run(token)
			codes <- outcome{code, string(body)}
		}(tokens[i%2])
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, body := run(tokens[2])
			codes <- outcome{code, string(body)}
		}()
	}
	wg.Wait()
	close(codes)
	ok, refused := 0, 0
	for result := range codes {
		switch result.code {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
			refused++
		default:
			t.Fatalf("unexpected execute status %d: %s\nexecution evidence:\n%s\nchild log:\n%s", result.code, result.body, recentExecutionEvidence(db, target), budgetChildTail())
		}
	}
	if ok != 6 || refused != 2 {
		t.Fatalf("delivered=%d refused=%d, want 6 and 2", ok, refused)
	}

	// A different server process, same window: the charges are not in memory.
	stop()
	base, _ = startBudgetChild(t, dsn)
	check := func(label string, want int) {
		t.Helper()
		code, body := run(tokens[2])
		if code != want {
			t.Fatalf("%s: HTTP %d (%s)\nchild log:\n%s", label, code, string(body), budgetChildTail())
		}
	}
	if code, body := run(tokens[0]); code != http.StatusTooManyRequests {
		t.Fatalf("restarted process admitted an exhausted owner: HTTP %d (%s)\nchild log:\n%s", code, string(body), budgetChildTail())
	}
	check("restarted process refused an owner with calls left", http.StatusOK)
	check("owner with one call left was refused", http.StatusOK)
	check("owner exceeded four calls after restart", http.StatusTooManyRequests)

	// Reconcile every settled charge of THESE owners with the execution it paid
	// for. Other tests share this metadata database, so the scope is explicit.
	var admitted, delivered, linked, mismatched int
	if err := db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(r.charged_rows),0),
			COALESCE(SUM(r.execution_id IS NOT NULL),0),
			COALESCE(SUM(CASE WHEN r.execution_id IS NOT NULL AND (e.id IS NULL OR e.status<>'success' OR e.row_count<>r.charged_rows OR p.owner_user_id<>r.owner_user_id) THEN 1 ELSE 0 END),0)
		FROM personal_query_reservations r
		LEFT JOIN query_executions e ON e.id=r.execution_id
		LEFT JOIN machine_principals p ON p.id=e.actor_machine_principal_id
		WHERE r.settled AND r.owner_user_id IN (?,?)`, ownerIDs...).Scan(&admitted, &delivered, &linked, &mismatched); err != nil {
		t.Fatal(err)
	}
	if admitted != 8 || delivered != 8 || linked != 8 || mismatched != 0 {
		t.Fatalf("reconciliation admitted=%d delivered=%d linked=%d mismatched=%d", admitted, delivered, linked, mismatched)
	}
}
