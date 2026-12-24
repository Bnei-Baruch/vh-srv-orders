package localdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequireLocal_AcceptsThisMachine(t *testing.T) {
	for _, dbURL := range []string{
		"postgres://postgres:pg@localhost:55442/base?sslmode=disable",
		"postgresql://postgres:pg@127.0.0.1:5432/copy",
		"postgres://postgres:pg@[::1]:5432/copy",
	} {
		t.Run(dbURL, func(t *testing.T) {
			assert.NoError(t, RequireLocal(dbURL))
		})
	}
}

func TestRequireLocal_RefusesAnyOtherHost(t *testing.T) {
	for _, dbURL := range []string{
		"postgres://user@db.example.org:5432/prod",
		"postgres://user@10.0.0.5/prod",
		"postgres://user@localhost.example.com/prod",
		"postgres://user@localhost/prod?host=db.example.org",
		"host=localhost dbname=prod",
		"",
	} {
		t.Run(dbURL, func(t *testing.T) {
			assert.Error(t, RequireLocal(dbURL))
		})
	}
}
