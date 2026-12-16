package pelecard

import "context"

const (
	// external_payments, which holds the Pelecard credentials and terminals.
	EXTERNAL_PAYMENTS_BASE_URL = "https://checkout.kbb1.com"

	// Action description constants
	MUH_HIYUV_NIKLAT = "חיוב נקלט"
	MUH_NIDHA        = "נדחה לא יחויב"
	MUH_BITUL        = "ביטול הוראת קבע ע\"י הלקוח"
	MUH_LOTAKIN      = "שונה סטאטוס (מתקין ללא תקין)"
)

// MuhlafimEntry represents a single muhlafim entry from the API
type MuhlafimEntry struct {
	Token             string `json:"Token"`
	ActionDescription string `json:"ActionDescription"`
	NewCardNumber     string `json:"NewCardNumber"`
	NewExpirationDate string `json:"NewExpirationDate"`
}

type Terminal struct {
	Name      string `json:"name"`
	PMX       string `json:"pmx"`
	ChargeURL string `json:"-"`
}

// The /vh charge routes, like the page routes in api.go: they run the same
// handlers as the shared /token/charge and /emv/charge. Every one of them
// requires a caller (the shared ones since external_payments 5582515); the
// shared ones are to be closed once nothing uses them.
var TokenTerminal = Terminal{Name: "token", PMX: "t", ChargeURL: EXTERNAL_PAYMENTS_BASE_URL + "/vh/token/charge"}
var EMVTerminal = Terminal{Name: "emv", PMX: "e", ChargeURL: EXTERNAL_PAYMENTS_BASE_URL + "/vh/emv/charge"}

// TerminalByPMX returns the Terminal for a given PMX value.
// PMX is the canonical identifier used across internal code, Priority, and Pelecard.
func TerminalByPMX(pmx string) Terminal {
	switch pmx {
	case TokenTerminal.PMX:
		return TokenTerminal
	case EMVTerminal.PMX:
		return EMVTerminal
	default:
		return Terminal{PMX: pmx}
	}
}

// ChargeRequest is the payment gateway request for token-based charges.
type ChargeRequest struct {
	// Pelecard gateway fields
	GoodURL    string `json:"GoodURL"`
	ErrorURL   string `json:"ErrorURL"`
	CancelURL  string `json:"CancelURL"`
	ApprovalNo string `json:"ApprovalNo"`
	Token      string `json:"Token"`

	// Payment / Priority fields
	Name         string  `json:"Name"`
	Price        float64 `json:"Price"`
	Currency     string  `json:"Currency"`
	Email        string  `json:"Email"`
	Phone        string  `json:"Phone"`
	Street       string  `json:"Street"`
	City         string  `json:"City"`
	Country      string  `json:"Country"`
	Participans  string  `json:"Participants"`
	Details      string  `json:"Details"`
	SKU          string  `json:"SKU"`
	VAT          string  `json:"VAT"`
	Installments int     `json:"Installments"`
	Language     string  `json:"Language"`
	Reference    string  `json:"Reference"`
	Organization string  `json:"Organization"`
	UserKey      string  `json:"UserKey"`
}

// ChargeExecutor executes a payment charge. Implementations include the live gateway
// client and the dry-run executor for testing.
type ChargeExecutor interface {
	Execute(ctx context.Context, request *ChargeRequest, terminal Terminal, orderID uint) (response map[string]interface{}, err error)
}
