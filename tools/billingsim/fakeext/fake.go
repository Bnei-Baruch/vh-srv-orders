package main

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const signingKeyID = "fake-kid"

// timeoutCaseHang is how long a "timeout" charge hangs: longer than any client
// timeout orders sets, so the client gives up first.
const timeoutCaseHang = 160 * time.Second

// Cases of a token charge, decided by orderCase. The bounds are per mille of
// order ids: a few of each kind of unknown outcome, a fifth declined.
const (
	caseTimeout = "timeout" // no answer: the client times out after sending
	casePending = "pending" // external_payments could not tell: {"status":"pending"}
	caseHTTP502 = "http502" // a proxy in front of it failed
	caseBadBody = "badbody" // 200 with a body that is not JSON
	caseDrop    = "drop"    // connection closed with no answer
	caseHTTP400 = "http400" // refused before any charge
	caseDecline = "decline" // the card was declined
	caseSuccess = "success"
)

type fake struct {
	key       *rsa.PrivateKey
	forbidden bool

	logMu sync.Mutex
	log   io.Writer
}

func newFake(key *rsa.PrivateKey, callLog io.Writer, forbidden bool) *fake {
	return &fake{key: key, log: callLog, forbidden: forbidden}
}

// orderCase reads the order id out of the user key orders sends ("ord-<id>")
// and maps it to a fixed case.
func orderCase(userKey string) (int, string) {
	id, err := strconv.Atoi(strings.TrimPrefix(userKey, "ord-"))
	if err != nil {
		return 0, "unknown-userkey"
	}
	switch h := uint64(id) * 2654435761 % 1000; {
	case h < 2:
		return id, caseTimeout
	case h < 40:
		return id, casePending
	case h < 80:
		return id, caseHTTP502
	case h < 120:
		return id, caseBadBody
	case h < 160:
		return id, caseDrop
	case h < 200:
		return id, caseHTTP400
	case h < 400:
		return id, caseDecline
	default:
		return id, caseSuccess
	}
}

func (f *fake) record(entry map[string]any) {
	entry["at"] = time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	f.logMu.Lock()
	defer f.logMu.Unlock()
	_, _ = f.log.Write(append(line, '\n'))
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeHTML(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/vh/token/charge" || path == "/vh/emv/charge" || path == "/token/charge" || path == "/emv/charge":
		f.charge(w, r)
	case strings.HasPrefix(path, "/vh/charge/"):
		f.chargeStatus(w, r)
	case path == "/token/muhlafim":
		writeJSON(w, http.StatusOK, map[string]any{})
	case strings.HasSuffix(path, "/protocol/openid-connect/token"):
		f.token(w)
	case strings.HasSuffix(path, "/protocol/openid-connect/certs"):
		f.certs(w)
	case strings.HasPrefix(path, "/v1/profile/"):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	case path == "/v1/profiles":
		writeJSON(w, http.StatusOK, []any{})
	case path == "/v1/quickbooks/contributions":
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": map[string]any{"found": false, "total": map[string]any{}}})
	case path == "/v1/europe/contributions/batch":
		europeNoContributions(w, r)
	case strings.HasPrefix(path, "/priority/"):
		writeJSON(w, http.StatusOK, map[string]any{"value": []any{}})
	default:
		f.record(map[string]any{"kind": "unhandled", "method": r.Method, "path": path})
		http.Error(w, "fakeext: unhandled "+path, http.StatusNotFound)
	}
}

func europeNoContributions(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Emails []string `json:"emails"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	results := []map[string]any{}
	for _, email := range req.Emails {
		results = append(results, map[string]any{"identifierType": "email", "identifier": email, "found": false})
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": map[string]any{"results": results}})
}

// chargeAnswer is what a charge on terminal gets for an order of case c. On
// EMV every case but a decline succeeds: a fallback after an unknown outcome
// goes through, which is the second charge a correct client never makes.
func (f *fake) chargeAnswer(terminal, c string) string {
	switch {
	case f.forbidden:
		return "http403"
	case terminal == "emv" && c != caseDecline:
		return caseSuccess
	default:
		return c
	}
}

func (f *fake) charge(w http.ResponseWriter, r *http.Request) {
	terminal := "token"
	if strings.Contains(r.URL.Path, "emv") {
		terminal = "emv"
	}
	var req struct {
		UserKey   string  `json:"UserKey"`
		Reference string  `json:"Reference"`
		Price     float64 `json:"Price"`
		Currency  string  `json:"Currency"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	orderID, c := orderCase(req.UserKey)
	answer := f.chargeAnswer(terminal, c)
	f.record(map[string]any{"kind": "charge", "route": r.URL.Path, "terminal": terminal, "order_id": orderID,
		"case": c, "answer": answer, "reference": req.Reference, "price": req.Price, "currency": req.Currency,
		"bearer": strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")})

	switch answer {
	case caseSuccess:
		writeJSON(w, http.StatusOK, map[string]any{"status": "success", "transaction_id": "fake-" + req.Reference})
	case caseDecline:
		writeJSON(w, http.StatusOK, map[string]any{"status": "declined", "error": "fake decline"})
	case casePending:
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending", "error": "left in-process (fake)"})
	case caseHTTP502:
		writeHTML(w, http.StatusBadGateway, "<html>502 Bad Gateway</html>")
	case caseHTTP400:
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "error": "fake bad request"})
	case "http403":
		writeJSON(w, http.StatusForbidden, map[string]any{"status": "error", "error": "key not allowed on this route (fake)"})
	case caseBadBody:
		writeHTML(w, http.StatusOK, "<html>not json</html>")
	case caseDrop:
		dropConnection(w)
	case caseTimeout:
		select {
		case <-r.Context().Done():
		case <-time.After(timeoutCaseHang):
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "success"})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "error": "unknown user key"})
	}
}

func dropConnection(w http.ResponseWriter) {
	if hijacker, ok := w.(http.Hijacker); ok {
		if conn, _, err := hijacker.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	w.WriteHeader(http.StatusInternalServerError)
}

// settledStatus is what external_payments says, when billing reconcile-pending
// asks, about a charge of case c: one settled state per unknown-outcome case,
// so every branch of the reconciler runs.
var settledStatus = map[string]string{
	casePending: "valid", caseTimeout: "valid", // charged after all
	caseHTTP502: "invalid",    // not charged
	caseBadBody: "in-process", // still unknown: stays held
	caseDrop:    "not-found",  // external_payments never got it
}

func (f *fake) chargeStatus(w http.ResponseWriter, r *http.Request) {
	orderID, c := orderCase(strings.TrimPrefix(r.URL.Path, "/vh/charge/"))
	status, ok := settledStatus[c]
	if !ok {
		status = "cancel"
	}
	f.record(map[string]any{"kind": "status", "order_id": orderID, "case": c, "answer": status,
		"reference": r.URL.Query().Get("reference")})
	if status == "not-found" {
		writeJSON(w, http.StatusNotFound, map[string]any{"status": "error", "error": "no such request"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status})
}

func (f *fake) token(w http.ResponseWriter) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "sub": "fake-client", "typ": "Bearer",
	})
	token.Header["kid"] = signingKeyID
	signed, err := token.SignedString(f.key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": signed, "expires_in": 3600, "token_type": "Bearer",
		"refresh_token": signed, "refresh_expires_in": 3600})
}

func (f *fake) certs(w http.ResponseWriter) {
	enc := base64.RawURLEncoding
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{{
		"kid": signingKeyID, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": enc.EncodeToString(f.key.N.Bytes()),
		"e": enc.EncodeToString(big.NewInt(int64(f.key.E)).Bytes()),
	}}})
}
