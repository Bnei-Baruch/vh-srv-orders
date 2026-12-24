// fakeext stands in for every external service the orders billing commands
// call, so a run without --dry-run exercises the real clients against scripted
// answers and nothing leaves this machine. See ../README.md.
//
//	external_payments: /vh/token/charge, /vh/emv/charge, the pre-#77 /token/charge
//	                   and /emv/charge, /token/muhlafim, /vh/charge/:userkey
//	keycloak:          */protocol/openid-connect/token and /certs (RS256)
//	profile:           /v1/profile/* -> 404 (orders falls back to the account email)
//	accounting:        quickbooks + europe -> no donations
//	priority:          /priority/* -> {"value": []}
//
// Each order's case is fixed by a hash of its order id, so every version of
// orders gets the same answer for the same order and two runs compare order by
// order. Every call is appended to the -log file as one JSON line.
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18990", "listen address (loopback only)")
	out := flag.String("log", "fakeext.jsonl", "call log, one JSON line per call")
	forbidden := flag.Bool("forbidden", false, "answer every charge with 403, as checkout does to a key not allowed on a route")
	flag.Parse()

	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Fatal(err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		log.Fatalf("refusing to listen on %q: loopback only", *addr)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		log.Fatal(err)
	}
	logFile, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	defer logFile.Close()

	log.Printf("fakeext listening on %s, logging calls to %s", *addr, *out)
	log.Fatal(http.ListenAndServe(*addr, newFake(key, logFile, *forbidden)))
}
