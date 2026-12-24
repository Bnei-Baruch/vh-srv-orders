// compare diffs two LOCAL copies of the orders DB that ran the same billing
// command on two versions of orders: per order, its status, its flag and its
// payments (status, terminal, amount, currency). Orders that ended the same are
// counted, the rest are grouped by how they changed. Given the fake's call logs
// it also sums up what each run sent to external_payments. See ../README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/Bnei-Baruch/vh-srv-orders/tools/billingsim/localdb"
)

func main() {
	before := flag.String("a", "", "postgres:// URL of the LOCAL copy run on the old version")
	after := flag.String("b", "", "postgres:// URL of the LOCAL copy run on the new version")
	since := flag.String("since", "", "compare only payments created at or after this RFC 3339 time (default: all)")
	callsBefore := flag.String("calls-a", "", "fakeext call log of the old version's run (optional)")
	callsAfter := flag.String("calls-b", "", "fakeext call log of the new version's run (optional)")
	examples := flag.Int("top", 15, "change patterns to list")
	flag.Parse()

	for _, dbURL := range []string{*before, *after} {
		if err := localdb.RequireLocal(dbURL); err != nil {
			log.Fatal(err)
		}
	}
	var sinceTime time.Time
	if *since != "" {
		var err error
		if sinceTime, err = time.Parse(time.RFC3339, *since); err != nil {
			log.Fatalf("-since: %v", err)
		}
	}

	ctx := context.Background()
	stateA, err := loadOrders(ctx, *before, sinceTime)
	if err != nil {
		log.Fatal(err)
	}
	stateB, err := loadOrders(ctx, *after, sinceTime)
	if err != nil {
		log.Fatal(err)
	}
	diffOrders(stateA, stateB).print(os.Stdout, *examples)

	for _, callLog := range []string{*callsBefore, *callsAfter} {
		if callLog == "" {
			continue
		}
		summary, err := summarizeCalls(callLog)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("\n%s\n", callLog)
		summary.print(os.Stdout)
	}
}
