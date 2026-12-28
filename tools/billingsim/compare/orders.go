package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// payment is one payment as the comparison sees it: its outcome and what it
// charged, without ids or references, which differ between two runs.
type payment struct {
	Status   string
	Terminal string // last letter of the reference: t (token) or e (EMV)
	Amount   float64
	Currency string
}

func (p payment) String() string {
	return p.Status + "/" + p.Terminal
}

type orderState struct {
	Status   string
	Flag     string
	Payments []payment
}

// outcome is the state with amounts left out: what changes groups by.
func (s orderState) outcome() string {
	parts := make([]string, len(s.Payments))
	for i, p := range s.Payments {
		parts[i] = p.String()
	}
	return fmt.Sprintf("%s %s [%s]", s.Status, s.Flag, strings.Join(parts, ","))
}

func (s orderState) equal(other orderState) bool {
	return s.Status == other.Status && s.Flag == other.Flag && slices.Equal(s.Payments, other.Payments)
}

func loadOrders(ctx context.Context, dbURL string, since time.Time) (map[int]orderState, error) {
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return nil, fmt.Errorf("loadOrders: %w", err)
	}
	defer pool.Close()

	orders := map[int]orderState{}
	rows, err := pool.Query(ctx, `SELECT id, COALESCE("Status", ''), COALESCE("Flag", '') FROM orders`)
	if err != nil {
		return nil, fmt.Errorf("loadOrders: orders: %w", err)
	}
	for rows.Next() {
		var id int
		var state orderState
		if err := rows.Scan(&id, &state.Status, &state.Flag); err != nil {
			rows.Close()
			return nil, fmt.Errorf("loadOrders: orders: %w", err)
		}
		orders[id] = state
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loadOrders: orders: %w", err)
	}

	rows, err = pool.Query(ctx, `
		SELECT "OrderID", COALESCE("PaymentStatus", ''), RIGHT(COALESCE("ParamX", ''), 1),
			COALESCE("Amount", 0), COALESCE("Currency", '')
		FROM payments WHERE "OrderID" IS NOT NULL AND deleted_at IS NULL AND created_at >= $1`, since)
	if err != nil {
		return nil, fmt.Errorf("loadOrders: payments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderID int
		var p payment
		if err := rows.Scan(&orderID, &p.Status, &p.Terminal, &p.Amount, &p.Currency); err != nil {
			return nil, fmt.Errorf("loadOrders: payments: %w", err)
		}
		state := orders[orderID]
		state.Payments = append(state.Payments, p)
		orders[orderID] = state
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loadOrders: payments: %w", err)
	}
	for id, state := range orders {
		sortPayments(state.Payments)
		orders[id] = state
	}
	return orders, nil
}

// sortPayments orders an order's payments the same way in both copies: their
// ids and creation times differ between runs, their contents do not.
func sortPayments(payments []payment) {
	sort.Slice(payments, func(i, j int) bool {
		a, b := payments[i], payments[j]
		if a.Terminal != b.Terminal {
			return a.Terminal > b.Terminal // token before EMV
		}
		if a.Status != b.Status {
			return a.Status < b.Status
		}
		if a.Currency != b.Currency {
			return a.Currency < b.Currency
		}
		return a.Amount < b.Amount
	})
}

type change struct {
	before, after string
}

type orderDiff struct {
	total, same, onlyA, onlyB int
	changes                   map[change]int
	example                   map[change]int
}

func diffOrders(stateA, stateB map[int]orderState) orderDiff {
	diff := orderDiff{changes: map[change]int{}, example: map[change]int{}}
	for id, a := range stateA {
		b, ok := stateB[id]
		if !ok {
			diff.onlyA++
			continue
		}
		diff.total++
		if a.equal(b) {
			diff.same++
			continue
		}
		key := change{before: a.outcome(), after: b.outcome()}
		if key.before == key.after {
			key.after += " (amounts differ)"
		}
		diff.changes[key]++
		if current, seen := diff.example[key]; !seen || id < current {
			diff.example[key] = id
		}
	}
	for id := range stateB {
		if _, ok := stateA[id]; !ok {
			diff.onlyB++
		}
	}
	return diff
}

func (d orderDiff) print(w io.Writer, top int) {
	fmt.Fprintf(w, "%d orders in both: %d the same, %d differ", d.total, d.same, d.total-d.same)
	if d.onlyA > 0 || d.onlyB > 0 {
		fmt.Fprintf(w, " (%d only in a, %d only in b: seed once, then copy)", d.onlyA, d.onlyB)
	}
	fmt.Fprintln(w)

	keys := make([]change, 0, len(d.changes))
	for key := range d.changes {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if d.changes[keys[i]] != d.changes[keys[j]] {
			return d.changes[keys[i]] > d.changes[keys[j]]
		}
		return d.example[keys[i]] < d.example[keys[j]]
	})
	for i, key := range keys {
		if i == top {
			fmt.Fprintf(w, "  ... %d more patterns\n", len(keys)-top)
			break
		}
		fmt.Fprintf(w, "  %6d  %s  ->  %s   e.g. order %d\n", d.changes[key], key.before, key.after, d.example[key])
	}
}
