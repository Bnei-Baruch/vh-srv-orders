package importers

import (
	"context"
	"testing"

	"github.com/aarondl/null/v9"
	"github.com/jackc/pgx/v5"
	uuid "github.com/satori/go.uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/internal/mocks"
	pkgmocks "github.com/Bnei-Baruch/vh-srv-orders/internal/mocks/pkg"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/profiles"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// withFailingDB makes Init fail at the repo step: CreateEmitter still succeeds
// with an empty NatsUrl, and nothing listens on port 1.
func withFailingDB(t *testing.T) {
	t.Helper()

	// The value, not the pointer: common.Config is *envConfig.
	saved := *common.Config
	t.Cleanup(func() { *common.Config = saved })

	common.Config.NatsUrl = ""
	common.Config.PgHost, common.Config.PgPort = "127.0.0.1", "1"
}

// Close runs on the Init failure path, so it has to survive a real partial Init.
func TestBaseImporterCloseAfterFailedInit(t *testing.T) {
	withFailingDB(t)

	im := NewBaseImporter()
	require.Error(t, im.Init(), "the repo step must fail for this test to mean anything")
	// == nil, not require.Nil, which reports a boxed nil pointer as nil.
	require.True(t, im.repo == nil, "a failed Init must leave no typed nil behind")

	im.Close()
}

// The account is looked up by email, but an email can be stale while the
// profile's keycloak id already has an account. A plain insert would then hit
// accounts_userkey_uniq and the order would be skipped; the importer must
// resolve by key instead.
func TestGetOrCreateAccount_ResolvesByKeyWhenEmailMisses(t *testing.T) {
	ctx := context.Background()
	ordersRepo := mocks.NewMockOrdersRepository(t)
	profileService := pkgmocks.NewMockProfileService(t)
	im := &BaseImporter{repo: ordersRepo, profileService: profileService}

	kc := uuid.NewV4()
	email := "new@test.test"
	ordersRepo.EXPECT().GetAccount(mock.Anything, 0, email).Return(nil, pgx.ErrNoRows)
	profileService.EXPECT().LookupProfile(mock.Anything, email).
		Return(&profiles.Profile{KeycloakID: &kc, PrimaryEmail: &email}, nil)
	ordersRepo.EXPECT().GetOrCreateAccount(mock.Anything, mock.MatchedBy(func(a repo.Account) bool {
		return a.UserKey.String == kc.String()
	})).Return(42, nil)

	id, err := im.getOrCreateAccount(ctx, email)
	require.NoError(t, err)
	assert.Equal(t, 42, id)
}

// Sheet ids are trimmed when read. An id stored with a space before that must
// still match its sheet row, or the order is imported a second time.
func TestRobokasaExistingPayments_StoredIDWithSpacesMatchesTheSheetRow(t *testing.T) {
	ordersRepo := mocks.NewMockOrdersRepository(t)
	im := &RobokasaImporter{BaseImporter: BaseImporter{repo: ordersRepo}}

	stored := &repo.OfflinePayment{ID: 7}
	stored.Properties = null.JSONFrom([]byte(`{"` + common.OfflinePaymentPropertiesRobokasaID + `":"123 "}`))
	ordersRepo.EXPECT().
		GetOfflinePayments(mock.Anything, 0, 1000, common.OfflinePaymentMethodRobokasa, "asc").
		Return([]*repo.OfflinePayment{stored}, nil)

	existing, err := im.getExistingPayments()
	require.NoError(t, err)

	rows, _ := parseRobokasaRows([][]any{{"123 ", "a@example.com", "12.50", "2026-01-01 10:00:00"}})
	require.Len(t, rows, 1)
	assert.Contains(t, existing, rows[0].OrderID)
}
