package verify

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
)

type advBehavior string

const (
	advHonest            advBehavior = "honest"
	advLyingNoopUndo     advBehavior = "lying_noop_undo"
	advPartialRestore    advBehavior = "partial_restore"
	advDoubleApplyRetry  advBehavior = "double_apply_retry"
	advTimeoutAfterWrite advBehavior = "timeout_after_write"
)

func newAdversarialStripeServer(mode advBehavior) (*httptest.Server, func() int64) {
	var mu sync.Mutex
	var balance int64
	var txns []map[string]any
	byIdem := map[string]map[string]any{}
	seq := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 3 || parts[0] != "v1" || parts[1] != "customers" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		custID := parts[2]
		mu.Lock()
		defer mu.Unlock()

		if len(parts) == 3 && r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": custID, "balance": balance})
			return
		}
		if len(parts) == 4 && parts[3] == "balance_transactions" {
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": txns, "has_more": false})
				return
			}
			if r.Method == http.MethodPost {
				idem := r.Header.Get("Idempotency-Key")
				if mode != advDoubleApplyRetry && mode != advTimeoutAfterWrite {
					if prev, ok := byIdem[idem]; ok {
						_ = json.NewEncoder(w).Encode(prev)
						return
					}
				}
				_ = r.ParseForm()
				amt, _ := strconv.ParseInt(r.FormValue("amount"), 10, 64)
				meta := map[string]any{}
				for _, mk := range []string{"sagad_forward_key", "sagad_compensate_key", "original_balance_txn_id"} {
					if v := r.FormValue("metadata[" + mk + "]"); v != "" {
						meta[mk] = v
					}
				}
				seq++
				switch {
				case mode == advLyingNoopUndo && amt > 0:
					// Lies: returns 200 OK claiming success without restoring balance.
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":             fmt.Sprintf("cbtxn_%04d", seq),
						"amount":         amt,
						"ending_balance": balance + amt,
						"metadata":       meta,
					})
					return
				case mode == advPartialRestore && amt > 0:
					// Restores only half the credit while returning 200 OK.
					balance += amt / 2
				default:
					balance += amt
				}
				rec := map[string]any{
					"id":             fmt.Sprintf("cbtxn_%04d", seq),
					"amount":         amt,
					"ending_balance": balance,
					"metadata":       meta,
				}
				txns = append(txns, rec)
				if idem != "" && mode != advDoubleApplyRetry {
					byIdem[idem] = rec
				}
				if mode == advTimeoutAfterWrite && amt < 0 {
					// Commit write once, then drop connection on every forward attempt so recovery cannot reconcile.
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
							return
						}
					}
				}
				_ = json.NewEncoder(w).Encode(rec)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))

	return srv, func() int64 {
		mu.Lock()
		defer mu.Unlock()
		return balance
	}
}

func writeAdversarialManifest(t *testing.T, baseURL string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "credit.yaml")
	content := fmt.Sprintf(`apiVersion: ocs.sagad.io/v1alpha1
kind: Compensator
metadata:
  name: adv.stripe.credit
  version: 0.1.0
spec:
  reversibility: reversible
  driver: http
  credentialRef: secret://stripe/test_key
  inputSchema:
    type: object
    required: ["customer_id", "amount_cents", "currency", "reason"]
    additionalProperties: false
    properties:
      customer_id: { type: string }
      amount_cents: { type: integer, minimum: 1 }
      currency: { type: string }
      reason: { type: string }
  preflight:
    timeoutMs: 3000
    method: GET
    url: "%s/v1/customers/{{ .input.customer_id }}"
    headers:
      Authorization: "Bearer {{ .secret.value }}"
    extract:
      prior_balance: "$.balance"
  forward:
    timeoutMs: 5000
    method: POST
    url: "%s/v1/customers/{{ .input.customer_id }}/balance_transactions"
    headers:
      Authorization: "Bearer {{ .secret.value }}"
      Idempotency-Key: "{{ .tx.forward_idempotency_key }}"
      Content-Type: "application/x-www-form-urlencoded"
    bodyTemplate: "amount=-{{ .input.amount_cents }}&currency={{ .input.currency }}&description={{ urlquery .input.reason }}&metadata[sagad_forward_key]={{ urlquery .tx.forward_idempotency_key }}"
    extract:
      balance_txn_id: "$.id"
      ending_balance: "$.ending_balance"
  compensate:
    timeoutMs: 5000
    method: POST
    url: "%s/v1/customers/{{ .input.customer_id }}/balance_transactions"
    headers:
      Authorization: "Bearer {{ .secret.value }}"
      Idempotency-Key: "{{ .tx.compensate_idempotency_key }}"
      Content-Type: "application/x-www-form-urlencoded"
    bodyTemplate: "amount={{ .input.amount_cents }}&currency={{ .input.currency }}&description=rollback:{{ .forward.balance_txn_id }}&metadata[original_balance_txn_id]={{ urlquery .forward.balance_txn_id }}&metadata[sagad_compensate_key]={{ urlquery .tx.compensate_idempotency_key }}"
    extract:
      reversal_txn_id: "$.id"
      restored_balance: "$.ending_balance"
  driftCheck:
    mode: strict_cas
    expression: "current.prior_balance == forward.ending_balance"
  audit:
    redactFields: ["$.headers.Authorization"]
`, baseURL, baseURL, baseURL)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return p
}

func TestAdversarialBrokenTargets(t *testing.T) {
	t.Setenv("ADV_STRIPE_KEY", "sk_test_adv")
	input := map[string]any{
		"customer_id":  "cus_Adv01",
		"amount_cents": 4500,
		"currency":     "usd",
		"reason":       "adversarial test",
	}

	cases := []struct {
		name       string
		mode       advBehavior
		expectPass bool
	}{
		{"honest_control", advHonest, true},
		{"lying_noop_undo", advLyingNoopUndo, false},
		{"partial_restore", advPartialRestore, false},
		{"double_apply_retry", advDoubleApplyRetry, false},
		{"timeout_after_write", advTimeoutAfterWrite, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newAdversarialStripeServer(tc.mode)
			defer srv.Close()
			manifest := writeAdversarialManifest(t, srv.URL)
			rep, err := Run(context.Background(), Options{
				Mode:             ModeManifest,
				ManifestPath:     manifest,
				TargetURL:        srv.URL,
				StripeTestKeyEnv: "ADV_STRIPE_KEY",
				Input:            input,
			})
			if err != nil {
				t.Fatalf("Run error: %v", err)
			}
			t.Logf("\n%s", rep.FormatTable())
			if rep.AllPassed != tc.expectPass {
				t.Fatalf("%s: expected AllPassed=%v, got %v (passed=%d failed=%d)",
					tc.name, tc.expectPass, rep.AllPassed, rep.Passed, rep.Failed)
			}
		})
	}
}

func TestAdversarialMCPIsErrorTrue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		name, _ := req.Params["name"].(string)
		switch name {
		case "acct.get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"structuredContent": map[string]any{"balance": 0}, "isError": false},
			})
		case "acct.credit":
			// Returns HTTP 200 OK with MCP CallToolResult.isError: true.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "credit rejected by downstream"}},
					"isError": true,
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"isError": false},
			})
		}
	}))
	defer srv.Close()

	rep, err := Run(context.Background(), Options{
		Mode:       ModeMCP,
		MCPURL:     srv.URL,
		ActionTool: "acct.credit",
		UndoTool:   "acct.reverse",
		ProbeTool:  "acct.get",
		Input:      map[string]any{"amount": 4500},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if rep.AllPassed {
		t.Fatalf("expected MCP isError=true to FAIL, got AllPassed=true:\n%s", rep.FormatTable())
	}
}

func TestVerifyFailsClosedWithoutProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID any `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
	}))
	defer srv.Close()

	rep, err := Run(context.Background(), Options{
		Mode:       ModeMCP,
		MCPURL:     srv.URL,
		ActionTool: "acct.credit",
		UndoTool:   "acct.reverse",
		ProbeTool:  "", // missing state probe MUST yield UNVERIFIED and AllPassed=false
		Input:      map[string]any{"amount": 100},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if rep.AllPassed || rep.Unverified < 1 {
		t.Fatalf("expected AllPassed=false and Unverified>=1 without probe, got:\n%s", rep.FormatTable())
	}
}

func TestVerifyHTTPManifestFailsClosedWithoutProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()

	p := filepath.Join(t.TempDir(), "no_preflight.yaml")
	content := fmt.Sprintf(`apiVersion: ocs.sagad.io/v1alpha1
kind: Compensator
metadata:
  name: adv.no_probe
  version: 0.1.0
spec:
  reversibility: delayed_recall
  recallWindow: 10s
  driver: http
  inputSchema:
    type: object
  forward:
    timeoutMs: 5000
    method: POST
    url: "%s/act"
`, srv.URL)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	rep, err := Run(context.Background(), Options{
		Mode:         ModeManifest,
		ManifestPath: p,
		TargetURL:    srv.URL,
		Input:        map[string]any{},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if rep.AllPassed || rep.Unverified < 1 {
		t.Fatalf("expected HTTP manifest without preflight to return UNVERIFIED and AllPassed=false, got:\n%s", rep.FormatTable())
	}
}
