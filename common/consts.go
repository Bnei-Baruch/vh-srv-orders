package common

const (
	ServiceName = "vh-srv-orders"

	ScheduledRetryDays = 14 // how long a declined first course charge is retried daily

	CtxEventBuilder = "EVENT_BUILDER"
	CtxRequestID    = "REQUEST_ID"
	CtxLogger       = "LOGGER"
	CtxTokenSource  = "TOKEN_SOURCE"
	CtxAuthClaims   = "AUTH_CLAIMS"

	RoleRoot           = "vh_root" // kong service clients has this role as well to allow inter-service communication
	RoleAdmin          = "vh_admin"
	RoleHelpHaverAdmin = "vh_helphaver_admin"

	CurrencyUSD = "USD"
	CurrencyEUR = "EUR"
	CurrencyNIS = "NIS"
	CurrencyRUR = "RUR"

	AccountTypePersonal = "personal"

	ProductTypeGlobalMembership = "globalmembership"
	ProductTypeDonation         = "donation"

	ProductSKU40033 = "40033" // miscellaneous
	ProductSKU40037 = "40037" // globalmembership

	OrderTypeRecurring = "recurring"
	OrderTypeRegular   = "regular"

	OrderStatusCancelled = "cancelled"
	//OrderStatusCancelledFailed = "cancelledFailed"
	OrderStatusNoSuccess = "nosuccess"
	OrderStatusPaid      = "paid"
	OrderStatusPending   = "pending"
	OrderStatusRefunded  = "refunded"
	OrderStatusSuccess   = "success"
	// Pay-at-course-end: card saved, first charge on starting_date. Outside every
	// status the monthly run, the skip rules and the membership checks look at.
	OrderStatusScheduled          = "scheduled"
	OrderStatusScheduledCancelled = "scheduled_cancelled"

	OrderLanguageEnglish = "EN"
	OrderLanguageHebrew  = "HE"
	OrderLanguageRussian = "RU"
	OrderLanguageSpanish = "ES"

	PaymentTypePelecard  = "pelecard"
	PaymentTypeManual    = "manual"
	PaymentTypeOffline   = "offline"
	PaymentTypeHelpHaver = "helphaver"

	PaymentStatusCancelled = "cancelled"
	PaymentStatusFailed    = "failed"
	PaymentStatusInvalid   = "invalid"
	PaymentStatusNoSuccess = "nosuccess"
	PaymentStatusPending   = "pending"
	PaymentStatusRefunded  = "refunded"
	PaymentStatusSuccess   = "success"

	OfflinePaymentMethodRobokasa       = "robokasa"
	OfflinePaymentPropertiesRobokasaID = "robokasa_id"

	OrderFlagToRenew        = "torenew"
	OrderFlagDuplicate      = "duplicate"
	OrderFlagDuplicates     = "duplicates"
	OrderFlagRenewed        = "renewed"
	OrderFlagMuhHiyuvNiklat = "muh_hiyuv_niklat"
	OrderFlagMuhNidha       = "muh_nidha"
	OrderFlagMuhBitul       = "muh_bitul"
	OrderFlagMuhLotakin     = "muh_lotakin"
	OrderFlagMuhAher        = "muh_aher"
	OrderFlagPaused         = "paused"
	OrderFlagSkip           = "skip"
	OrderFlagPricingError   = "pricing_error"
	// OrderFlagChargePending: the renewal charge's outcome is unknown (see
	// pelecard.ErrOutcomeUnknown). Out of torenew so a re-run of billing does
	// not charge it again; billing reconcile-pending settles it.
	OrderFlagChargePending = "charge_pending"

	HHGrantTypeHayal  = "hh-hayal"
	HHGrantTypeGimlaj = "hh-gimlaj"
	HHGrantTypeOther  = "hh-other"

	HHRequestStatusRequested = "REQUESTED"
	HHRequestStatusApproved  = "APPROVED"
	HHRequestStatusDenied    = "DENIED"
)

var HHGrantTypes = []string{HHGrantTypeHayal, HHGrantTypeGimlaj, HHGrantTypeOther}

var RoleAnyAdmin = []string{RoleRoot, RoleAdmin, RoleHelpHaverAdmin}

// This gets set at build time via `-ldflags "-X ..."`
var GitSHA string = "local"
