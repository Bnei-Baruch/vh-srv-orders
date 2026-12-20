package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiffOrders_GroupsChangesAndIgnoresPaymentOrder(t *testing.T) {
	token := payment{Status: "failed", Terminal: "t", Amount: 80, Currency: "NIS"}
	emv := payment{Status: "success", Terminal: "e", Amount: 80, Currency: "NIS"}
	held := payment{Status: "pending", Terminal: "t", Amount: 80, Currency: "NIS"}
	before := map[int]orderState{
		1: {Status: "paid", Flag: "renewed", Payments: []payment{token, emv}},
		2: {Status: "paid", Flag: "renewed", Payments: []payment{token, emv}},
		3: {Status: "paid", Flag: "renewed", Payments: []payment{held}},
		4: {Status: "paid", Flag: "renewed", Payments: []payment{held}},
	}
	after := map[int]orderState{
		1: {Status: "paid", Flag: "charge_pending", Payments: []payment{held}},
		2: {Status: "paid", Flag: "charge_pending", Payments: []payment{held}},
		3: {Status: "paid", Flag: "renewed", Payments: []payment{held}},
		4: {Status: "paid", Flag: "renewed", Payments: []payment{{Status: "pending", Terminal: "t", Amount: 40, Currency: "NIS"}}},
		5: {Status: "scheduled"},
	}

	diff := diffOrders(before, after)

	assert.Equal(t, 4, diff.total)
	assert.Equal(t, 1, diff.same)
	assert.Equal(t, 1, diff.onlyB)
	assert.Equal(t, 2, diff.changes[change{
		before: "paid renewed [failed/t,success/e]",
		after:  "paid charge_pending [pending/t]",
	}])
	assert.Equal(t, 1, diff.changes[change{
		before: "paid renewed [pending/t]",
		after:  "paid renewed [pending/t] (amounts differ)",
	}])

	var out bytes.Buffer
	diff.print(&out, 10)
	assert.Contains(t, out.String(), "4 orders in both: 1 the same, 3 differ")
	assert.Contains(t, out.String(), "e.g. order 1")
}

func TestSortPayments_PutsTokenFirstWhateverTheInsertOrder(t *testing.T) {
	payments := []payment{
		{Status: "success", Terminal: "e"},
		{Status: "failed", Terminal: "t"},
	}

	sortPayments(payments)

	assert.Equal(t, "t", payments[0].Terminal)
}

func TestReadCalls_CountsChargesStatusesAndUnhandled(t *testing.T) {
	log := strings.Join([]string{
		`{"kind":"charge","route":"/vh/token/charge","case":"pending","answer":"pending","bearer":true}`,
		`{"kind":"charge","route":"/vh/token/charge","case":"pending","answer":"pending","bearer":false}`,
		`{"kind":"status","case":"pending","answer":"valid"}`,
		`{"kind":"unhandled","path":"/new/route"}`,
	}, "\n")

	summary, err := readCalls(strings.NewReader(log))

	require.NoError(t, err)
	assert.Equal(t, 2, summary.counts["charge /vh/token/charge  case pending -> pending"])
	assert.Equal(t, 1, summary.counts["status  case pending -> valid"])
	assert.Equal(t, 1, summary.noBearer)
	assert.Equal(t, 1, summary.unhandled["/new/route"])
}
