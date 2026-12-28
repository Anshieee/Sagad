package verify_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArulSrivastva/Sagad/packages/core/verify"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestVerifyManifestStrictStripeMock(t *testing.T) {
	var mu sync.Mutex
	balance := 0
	invoiceFinalized := false
	txns := make([]map[string]any, 0)
	byKey := make(map[string]map[string]any)

	stripeMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/balance_transactions") {
			// Reject unknown query params like real Stripe.
			for p := range r.URL.Query() {
				if p != "limit" && p != "starting_after" && p != "ending_before" && p != "created" && p != "invoice" {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "parameter_unknown", "param": p}})
					return
				}
			}
			mu.Lock()
			data := append([]map[string]any{}, txns...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data, "has_more": false})
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			bal := balance
			invFin := invoiceFinalized
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"balance":           bal,
				"invoice_finalized": invFin,
			})
			return
		}
		_ = r.ParseForm()
		amt, _ := strconv.Atoi(r.FormValue("amount"))
		key := r.Header.Get("Idempotency-Key")
		mu.Lock()
		defer mu.Unlock()
		if key != "" {
			if prev, ok := byKey[key]; ok {
				_ = json.NewEncoder(w).Encode(prev)
				return
			}
		}
		balance += amt
		meta := map[string]any{"reversed": "false"}
		if fk := r.FormValue("metadata[sagad_forward_key]"); fk != "" {
			meta["sagad_forward_key"] = fk
		}
		if ck := r.FormValue("metadata[sagad_compensate_key]"); ck != "" {
			meta["sagad_compensate_key"] = ck
		}
		if orig := r.FormValue("metadata[original_balance_txn_id]"); orig != "" {
			meta["original_balance_txn_id"] = orig
			for _, txn := range txns {
				if txn["id"] == orig {
					if m, ok := txn["metadata"].(map[string]any); ok {
						m["reversed"] = "true"
					}
				}
			}
		}
		txn := map[string]any{
			"id":             fmt.Sprintf("cbtxn_%d", len(txns)+1),
			"amount":         amt,
			"ending_balance": balance,
			"metadata":       meta,
		}
		txns = append(txns, txn)
		if key != "" {
			byKey[key] = txn
		}
		_ = json.NewEncoder(w).Encode(txn)
	}))
	defer stripeMock.Close()

	manifestYAML := `apiVersion: ocs.sagad.io/v1alpha1
kind: Compensator
metadata:
  name: stripe.customer_balance.credit
  version: 0.1.0
spec:
  reversibility: reversible
  driver: http
  inputSchema:
    type: object
    required: ["customer_id", "amount_cents"]
  preflight:
    timeoutMs: 3000
    method: GET
    url: "` + stripeMock.URL + `/v1/customers/{{ .input.customer_id }}"
    extract:
      prior_balance: "$.balance"
      invoice_finalized: "$.invoice_finalized"
  forward:
    timeoutMs: 3000
    method: POST
    url: "` + stripeMock.URL + `/v1/customers/{{ .input.customer_id }}/balance_transactions"
    headers:
      Idempotency-Key: "{{ .tx.forward_idempotency_key }}"
      Content-Type: "application/x-www-form-urlencoded"
    bodyTemplate: "amount=-{{ .input.amount_cents }}&metadata[sagad_forward_key]={{ urlquery .tx.forward_idempotency_key }}"
    extract:
      balance_txn_id: "$.id"
      ending_balance: "$.ending_balance"
  compensate:
    timeoutMs: 3000
    method: POST
    url: "` + stripeMock.URL + `/v1/customers/{{ .input.customer_id }}/balance_transactions"
    headers:
      Idempotency-Key: "{{ .tx.compensate_idempotency_key }}"
      Content-Type: "application/x-www-form-urlencoded"
    bodyTemplate: "amount={{ .input.amount_cents }}&metadata[original_balance_txn_id]={{ urlquery .forward.balance_txn_id }}&metadata[sagad_compensate_key]={{ urlquery .tx.compensate_idempotency_key }}"
    extract:
      reversal_txn_id: "$.id"
  driftCheck:
    mode: strict_cas
    expression: "current.prior_balance == forward.ending_balance"
  reversibilityGuard:
    condition: "current.invoice_finalized != true"
    onViolation: route_dlq
    reason: "Balance credit already consumed by a finalized invoice"
`
	mPath := filepath.Join(t.TempDir(), "stripe.yaml")
	if err := os.WriteFile(mPath, []byte(manifestYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := verify.Run(context.Background(), verify.Options{
		Mode:         verify.ModeManifest,
		ManifestPath: mPath,
		TargetURL:    stripeMock.URL,
		Input:        map[string]any{"customer_id": "cus_Verify1", "amount_cents": 2500},
	})
	if err != nil {
		t.Fatalf("verify.Run: %v", err)
	}
	if !report.AllPassed {
		t.Fatalf("expected all phases pass, got:\n%s", report.FormatTable())
	}
	if len(report.Phases) != 6 {
		t.Fatalf("expected 6 phases, got %d", len(report.Phases))
	}
	// Verify JSON & Markdown formatters.
	if _, err := report.FormatJSON(); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	if md := report.FormatMarkdown(); !strings.Contains(md, "HAPPY_PATH_ROUNDTRIP") {
		t.Fatalf("FormatMarkdown missing phase name: %s", md)
	}
}

func TestVerifyStandaloneMCPMode(t *testing.T) {
	var mu sync.Mutex
	counter := 0

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		name, _ := req.Params["name"].(string)
		mu.Lock()
		switch name {
		case "inc":
			counter++
		case "dec":
			counter--
		}
		val := counter
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  map[string]any{"value": val},
		})
	}))
	defer mcpSrv.Close()

	report, err := verify.Run(context.Background(), verify.Options{
		Mode:       verify.ModeMCP,
		MCPURL:     mcpSrv.URL,
		ActionTool: "inc",
		UndoTool:   "dec",
		ProbeTool:  "get",
		Input:      map[string]any{},
	})
	if err != nil {
		t.Fatalf("mcp verify failed: %v", err)
	}
	if !report.AllPassed || report.Passed != 1 {
		t.Fatalf("expected 1 passed phase in MCP mode, got:\n%s", report.FormatTable())
	}

	// Negative case: buggy undo tool that does not restore state must FAIL.
	badReport, err := verify.Run(context.Background(), verify.Options{
		Mode:       verify.ModeMCP,
		MCPURL:     mcpSrv.URL,
		ActionTool: "inc",
		UndoTool:   "noop",
		ProbeTool:  "get",
		Input:      map[string]any{},
	})
	if err != nil {
		t.Fatalf("bad mcp verify unexpected error: %v", err)
	}
	if badReport.AllPassed || badReport.Failed != 1 {
		t.Fatalf("expected FAIL for non-reversing undo tool, got:\n%s", badReport.FormatTable())
	}
}

func TestVerifyPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("SAGAD_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("SAGAD_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	defer pool.Close()

	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS verify_orders (
			id TEXT PRIMARY KEY,
			status TEXT NOT NULL
		);
		INSERT INTO verify_orders (id, status) VALUES ('ord_v1', 'delivered')
		ON CONFLICT (id) DO UPDATE SET status = 'delivered';
	`); err != nil {
		t.Fatalf("seed verify_orders: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS verify_orders`)
	})

	manifestYAML := `apiVersion: ocs.sagad.io/v1alpha1
kind: Compensator
metadata:
  name: postgres.verify_orders.update
  version: 0.1.0
spec:
  reversibility: reversible
  driver: postgres
  inputSchema:
    type: object
    required: ["order_id", "new_status"]
  preflight:
    timeoutMs: 3000
    sql: "SELECT status FROM verify_orders WHERE id = $1"
    params: ["{{ .input.order_id }}"]
    extract:
      prior_status: "status"
  forward:
    timeoutMs: 3000
    sql: "UPDATE verify_orders SET status = $2 WHERE id = $1 RETURNING status"
    params: ["{{ .input.order_id }}", "{{ .input.new_status }}"]
    extract:
      applied_status: "status"
  compensate:
    timeoutMs: 3000
    sql: "UPDATE verify_orders SET status = $2 WHERE id = $1 AND status = $3"
    params: ["{{ .input.order_id }}", "{{ .preflight.prior_status }}", "{{ .forward.applied_status }}"]
  driftCheck:
    mode: strict_cas
`
	mPath := filepath.Join(t.TempDir(), "pg.yaml")
	if err := os.WriteFile(mPath, []byte(manifestYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := verify.Run(ctx, verify.Options{
		Mode:         verify.ModeManifest,
		ManifestPath: mPath,
		PostgresDSN:  dsn,
		Input:        map[string]any{"order_id": "ord_v1", "new_status": "disputed"},
	})
	if err != nil {
		t.Fatalf("postgres verify failed: %v", err)
	}
	if !report.AllPassed {
		t.Fatalf("expected all postgres phases pass, got:\n%s", report.FormatTable())
	}
}

func TestVerifyStripeTestMode(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("SAGAD_STRIPE_TEST_KEY"))
	if key == "" {
		t.Skip("SAGAD_STRIPE_TEST_KEY not set")
	}
	if strings.HasPrefix(key, "sk_live_") {
		t.Fatalf("refusing to run live sandbox test with sk_live_ key")
	}
	if !strings.HasPrefix(key, "sk_test_") {
		t.Fatalf("SAGAD_STRIPE_TEST_KEY must start with sk_test_")
	}

	start := time.Now()
	client := &http.Client{Timeout: 15 * time.Second}

	// Create disposable Stripe test customer.
	createReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://api.stripe.com/v1/customers",
		strings.NewReader("description=sagad-verify-sandbox-ephemeral"))
	if err != nil {
		t.Fatalf("build create customer request: %v", err)
	}
	createReq.Header.Set("Authorization", "Bearer "+key)
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(createReq)
	if err != nil {
		t.Fatalf("create Stripe test customer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("create Stripe test customer returned HTTP %d", resp.StatusCode)
	}
	var cust struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cust); err != nil || cust.ID == "" {
		t.Fatalf("decode Stripe test customer failed: err=%v id=%q", err, cust.ID)
	}
	t.Logf("Created disposable Stripe test customer: %s", cust.ID)

	t.Cleanup(func() {
		delReq, delErr := http.NewRequestWithContext(context.Background(), http.MethodDelete,
			"https://api.stripe.com/v1/customers/"+cust.ID, nil)
		if delErr != nil {
			t.Logf("cleanup request error for %s: %v", cust.ID, delErr)
			return
		}
		delReq.Header.Set("Authorization", "Bearer "+key)
		delResp, doErr := client.Do(delReq)
		if doErr != nil {
			t.Logf("cleanup DELETE error for %s: %v", cust.ID, doErr)
			return
		}
		_ = delResp.Body.Close()
		t.Logf("Cleaned up disposable Stripe test customer: %s (HTTP %d)", cust.ID, delResp.StatusCode)
	})

	manifestPath := filepath.Join("..", "..", "..", "compensators", "stripe", "customer_balance_credit.yaml")
	report, err := verify.Run(context.Background(), verify.Options{
		Mode:             verify.ModeManifest,
		ManifestPath:     manifestPath,
		TargetURL:        "https://api.stripe.com",
		StripeTestKeyEnv: "SAGAD_STRIPE_TEST_KEY",
		Input: map[string]any{
			"customer_id":  cust.ID,
			"amount_cents": 4500,
			"currency":     "usd",
			"reason":       "sagad live sandbox verification",
		},
	})
	if err != nil {
		t.Fatalf("live Stripe verify failed: %v", err)
	}
	t.Logf("Live Stripe verify completed in %s for %s:\n%s", time.Since(start).Round(time.Millisecond), cust.ID, report.FormatTable())
	if !report.AllPassed {
		t.Fatalf("expected live Stripe verify AllPassed=true, got passed=%d failed=%d unverified=%d",
			report.Passed, report.Failed, report.Unverified)
	}
}
