package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ArulSrivastva/Sagad/packages/core/verify"
	"github.com/spf13/cobra"
)

func newDemoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "demo",
		Short: "Run a zero-setup local fault-verification demo (no Docker, no API keys, no YAML)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			tDir, err := os.MkdirTemp("", "sagad-demo-*")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(tDir) }()

			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintln(out, "Sagad Zero-Setup Demo (embedded SQLite ledger + strict in-process Stripe simulator)")
			_, _ = fmt.Fprintln(out)

			// 1. Run against a broken undo (silently drops reversal write) -> FAIL caught!
			brokenSrv := newDemoStripeServer(true)
			defer brokenSrv.Close()
			brokenManifest, err := writeDemoManifest(tDir, "broken.yaml", brokenSrv.URL)
			if err != nil {
				return err
			}
			if err := os.Setenv("SAGAD_DEMO_STRIPE_KEY", "demo_sk_local"); err != nil {
				return err
			}

			_, _ = fmt.Fprintln(out, "[1/2] Testing lying no-op undo (target returns 200 OK without restoring balance)...")
			brokenRep, err := verify.Run(cmd.Context(), verify.Options{
				Mode:             verify.ModeManifest,
				ManifestPath:     brokenManifest,
				TargetURL:        brokenSrv.URL,
				StripeTestKeyEnv: "SAGAD_DEMO_STRIPE_KEY",
				Input: map[string]any{
					"customer_id":  "cus_Demo01",
					"amount_cents": 4500,
					"currency":     "usd",
					"reason":       "demo goodwill credit",
				},
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprint(out, brokenRep.FormatTable())
			_, _ = fmt.Fprintln(out)

			// 2. Run against a correct undo -> PASS!
			fixedSrv := newDemoStripeServer(false)
			defer fixedSrv.Close()
			fixedManifest, err := writeDemoManifest(tDir, "fixed.yaml", fixedSrv.URL)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(out, "[2/2] Testing fixed idempotent undo (all 6 fault phases)...")
			fixedRep, err := verify.Run(cmd.Context(), verify.Options{
				Mode:             verify.ModeManifest,
				ManifestPath:     fixedManifest,
				TargetURL:        fixedSrv.URL,
				StripeTestKeyEnv: "SAGAD_DEMO_STRIPE_KEY",
				Input: map[string]any{
					"customer_id":  "cus_Demo01",
					"amount_cents": 4500,
					"currency":     "usd",
					"reason":       "demo goodwill credit",
				},
			})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprint(out, fixedRep.FormatTable())
			return nil
		},
	}
}

func writeDemoManifest(dir, name, baseURL string) (string, error) {
	p := filepath.Join(dir, name)
	content := fmt.Sprintf(`apiVersion: ocs.sagad.io/v1alpha1
kind: Compensator
metadata:
  name: demo.stripe.customer_balance.credit
  version: 0.1.0
spec:
  reversibility: reversible
  driver: http
  credentialRef: secret://stripe/api_key_restricted_balance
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
  reversibilityGuard:
    condition: "current.invoice_finalized != true"
    onViolation: route_dlq
    reason: "Balance credit already consumed by a finalized invoice"
  audit:
    redactFields: ["$.headers.Authorization"]
`, baseURL, baseURL, baseURL)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		return "", err
	}
	return p, nil
}

func newDemoStripeServer(breakUndo bool) *httptest.Server {
	var mu sync.Mutex
	balances := map[string]int64{}
	txns := map[string][]map[string]any{}
	byIdem := map[string]map[string]any{}
	seq := 0

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			_ = json.NewEncoder(w).Encode(map[string]any{"id": custID, "balance": balances[custID]})
			return
		}
		if len(parts) == 4 && parts[3] == "balance_transactions" {
			if r.Method == http.MethodGet {
				for k := range r.URL.Query() {
					if k != "limit" && k != "starting_after" {
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "parameter_unknown", "param": k}})
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": txns[custID], "has_more": false})
				return
			}
			if r.Method == http.MethodPost {
				idem := r.Header.Get("Idempotency-Key")
				if prev, ok := byIdem[idem]; ok {
					_ = json.NewEncoder(w).Encode(prev)
					return
				}
				if err := r.ParseForm(); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				amt, _ := strconv.ParseInt(r.FormValue("amount"), 10, 64)
				meta := map[string]any{}
				for _, mk := range []string{"sagad_forward_key", "sagad_compensate_key", "original_balance_txn_id"} {
					if v := r.FormValue("metadata[" + mk + "]"); v != "" {
						meta[mk] = v
					}
				}
				seq++
				// In broken mode, lie: return 200 OK claiming success without restoring balance.
				if breakUndo && amt > 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":             fmt.Sprintf("cbtxn_%04d", seq),
						"amount":         amt,
						"ending_balance": balances[custID] + amt,
						"metadata":       meta,
					})
					return
				}
				balances[custID] += amt
				rec := map[string]any{
					"id":             fmt.Sprintf("cbtxn_%04d", seq),
					"amount":         amt,
					"ending_balance": balances[custID],
					"metadata":       meta,
				}
				txns[custID] = append(txns[custID], rec)
				if idem != "" {
					byIdem[idem] = rec
				}
				_ = json.NewEncoder(w).Encode(rec)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}
