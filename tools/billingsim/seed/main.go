// seed registers students for a pay-at-course-end coupon (#100) in a LOCAL copy
// of the orders DB, through the same repo calls the API makes: CreateCoupon,
// RedeemCoupon (POST /v2/coupon/redeem), CreateScheduledOrder
// (POST /v2/transaction/scheduled) and UpdateOrdersToken (the card page's
// update_token). The coupon's charge day is a few minutes ahead, so the
// registrations become due for `billing charge-scheduled` shortly after.
//
// Students are accounts with a keycloak id and an email and no order at all
// under either, so none is already a member. The query has no index to use on
// a production-sized copy without #109's: expect minutes.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/events"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
	"github.com/Bnei-Baruch/vh-srv-orders/tools/billingsim/localdb"
)

type seedEvents struct{}

func (seedEvents) BuildEvent(eventType string, payload map[string]interface{}) events.Event {
	return events.MakeEvent(eventType, payload)
}

func main() {
	dbURL := flag.String("db", "", "postgres:// URL of the LOCAL copy")
	count := flag.Int("n", 400, "students to register")
	code := flag.String("code", "SIMCOURSE", "coupon code to create")
	chargeIn := flag.Duration("charge-in", 3*time.Minute, "charge day = now + this")
	flag.Parse()
	if err := localdb.RequireLocal(*dbURL); err != nil {
		log.Fatal(err)
	}

	ctx := context.WithValue(context.Background(), common.CtxEventBuilder, events.EventBuilder(seedEvents{}))
	db, err := repo.NewOrdersDBUrl(ctx, *dbURL, new(events.NoopEmitter))
	if err != nil {
		log.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, *dbURL)
	if err != nil {
		log.Fatal(err)
	}

	// Students: accounts with a keycloak id and an email, no membership order at
	// all (so not "already paying"), no helphaver grant, one per email.
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT ON (LOWER(a."Email")) a."UserKey", a."Email", COALESCE(a."FirstName",''),
			COALESCE(a."LastName",''), COALESCE(a."Country",'')
		FROM accounts a
		WHERE COALESCE(a."UserKey",'') <> '' AND COALESCE(a."Email",'') <> ''
			AND NOT EXISTS (SELECT 1 FROM orders o JOIN accounts b ON b.id = o."AccountID"
				WHERE LOWER(b."Email") = LOWER(a."Email") OR b."UserKey" = a."UserKey")
			AND NOT EXISTS (SELECT 1 FROM hh_grants g WHERE g.keycloak_id = a."UserKey")
		ORDER BY LOWER(a."Email"), a.id
		LIMIT $1`, *count)
	if err != nil {
		log.Fatal(err)
	}
	type student struct{ kc, email, first, last, country string }
	var students []student
	for rows.Next() {
		var s student
		if err := rows.Scan(&s.kc, &s.email, &s.first, &s.last, &s.country); err != nil {
			log.Fatal(err)
		}
		students = append(students, s)
	}
	rows.Close()

	chargeOn := time.Now().Add(*chargeIn).Truncate(time.Second)
	pct := 50.0
	props, _ := json.Marshal(repo.CouponProperties{DiscountPct: &pct})
	c, err := db.CreateCoupon(ctx, repo.Coupon{
		Code: *code, Type: "percent", Properties: null.JSONFrom(props), Enabled: true,
		RedeemFrom: time.Now().Add(-time.Hour), RedeemUntil: chargeOn, BenefitMonths: null.IntFrom(2),
		MaxRedemptions: 100000, ChargeOn: null.TimeFrom(chargeOn),
	})
	if err != nil {
		log.Fatal("CreateCoupon: ", err)
	}

	registered, failed := 0, map[string]int{}
	for _, s := range students {
		if _, err := db.RedeemCoupon(ctx, s.kc, c.Code, s.country); err != nil {
			failed["redeem: "+err.Error()]++
			continue
		}
		order, err := db.CreateScheduledOrder(ctx, repo.RequestOrder{
			UserKey: null.StringFrom(s.kc), Email: null.StringFrom(s.email),
			FirstName: null.StringFrom(s.first), LastName: null.StringFrom(s.last),
			Country: null.StringFrom(s.country), Currency: null.StringFrom(common.CurrencyNIS),
			Organization: null.StringFrom("ben2"), OrderLanguage: null.StringFrom(common.OrderLanguageEnglish),
		})
		if err != nil {
			failed["scheduled: "+err.Error()]++
			continue
		}
		if err := db.UpdateOrdersToken(ctx, repo.RequestUpdateToken{
			Token: fmt.Sprintf("SIM-TOKEN-%d", order.ID), OrderId: int(order.ID),
			ParamX: fmt.Sprintf("new_token_%d", order.ID), CardNumber: "1234", CardExp: "1230",
		}); err != nil {
			failed["token: "+err.Error()]++
			continue
		}
		registered++
	}
	log.Printf("coupon %d charge_on %s: students=%d registered=%d failed=%v",
		c.ID, chargeOn.UTC().Format(time.RFC3339), len(students), registered, failed)
}
