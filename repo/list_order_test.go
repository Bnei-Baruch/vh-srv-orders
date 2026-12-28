package repo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/events"
	"github.com/Bnei-Baruch/vh-srv-orders/events/eventstest"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/testutil"
)

// One bulk UPDATE stamps every row it touches with the same now(), so a list
// ordered by a timestamp alone has ties, and LIMIT/OFFSET pages over ties can
// repeat or skip rows. Every paged list breaks them with the row id, in the
// same direction as the timestamp.
func TestListOrderBy_BreaksTiesByID(t *testing.T) {
	to := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	ordersDefault := func() string {
		_, orderBy, _ := buildAndGetOrdersWhereQuery(nil, &to, "", "", "", "", "", 0, "", "", "")
		return orderBy
	}
	ordersByPaymentDate := func() string {
		_, orderBy, _ := buildAndGetOrdersWhereQuery(nil, &to, "", "", "", "", "", 0, "", "", "asc")
		return orderBy
	}
	payments := func(orderByCreatedAt string) func() string {
		return func() string {
			_, orderBy, _ := buildAndGetPaymentsWhereQuery(nil, &to, "", "", "", "", 0, "", nil, 0, orderByCreatedAt)
			return orderBy
		}
	}
	offline := func(orderByCreatedAt string) func() string {
		return func() string {
			_, orderBy, _, err := buildAndGetOfflinePaymentsWhereQuery("", orderByCreatedAt)
			require.NoError(t, err)
			return orderBy
		}
	}

	cases := []struct {
		name  string
		build func() string
		want  string
	}{
		{"accounts", func() string { _, orderBy, _ := buildAndGetAccountsWhereQuery(""); return orderBy }, " ORDER BY updated_at DESC, id DESC"},
		{"card details", func() string { _, orderBy := buildAndGetCardDetailsWhereQuery(); return orderBy }, " ORDER BY updated_at DESC, id DESC"},
		{"orders", ordersDefault, " ORDER BY updated_at DESC, o.id DESC"},
		{"orders by payment date", ordersByPaymentDate, ` ORDER BY COALESCE(o."PaymentDate", o.created_at) asc, o.starting_date asc, o.id asc`},
		{"payment activities", func() string { _, orderBy, _ := buildAndGetWherePaymentActQuery("", "", "", ""); return orderBy }, " ORDER BY p.created_at DESC, p.id DESC"},
		{"payments", payments(""), " ORDER BY p.updated_at DESC, p.id DESC"},
		{"payments by created_at", payments("desc"), " ORDER BY p.created_at desc, p.id desc"},
		{"offline payments", offline(""), " ORDER BY p.updated_at DESC, p.id DESC"},
		{"offline payments by created_at", offline("asc"), " ORDER BY p.created_at asc, p.id asc"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, c.build())
		})
	}
}

// Paging through accounts that share one updated_at returns each exactly once,
// newest id first.
func TestGetAllAccounts_PagesOverTiedTimestamps(t *testing.T) {
	dbURL, err := testutil.NewTestOrdersDB(t, context.Background())
	require.NoError(t, err)
	ctx := eventstest.WithTestEventBuilder(t, context.Background())
	o, err := NewOrdersDBUrl(ctx, dbURL, new(events.NoopEmitter))
	require.NoError(t, err)
	t.Cleanup(o.Close)

	pool := testutil.NewTestPool(t, dbURL)
	_, err = pool.Exec(ctx, `INSERT INTO accounts ("Email", updated_at)
		SELECT 'tie' || n || '@x.test', '2026-01-01T00:00:00Z' FROM generate_series(1, 23) AS n`)
	require.NoError(t, err)
	var wantIDs []int
	rows, err := pool.Query(ctx, `SELECT id FROM accounts ORDER BY id DESC`)
	require.NoError(t, err)
	for rows.Next() {
		var id int
		require.NoError(t, rows.Scan(&id))
		wantIDs = append(wantIDs, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, wantIDs, 23)

	var gotIDs []int
	for skip := 0; skip < 30; skip += 5 {
		page, err := o.GetAllAccounts(ctx, skip, 5, "")
		require.NoError(t, err)
		for _, a := range page {
			gotIDs = append(gotIDs, a.ID)
		}
	}
	assert.Equal(t, wantIDs, gotIDs)
}
