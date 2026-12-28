package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/spf13/cobra"

	"github.com/Bnei-Baruch/vh-srv-orders/common"
	"github.com/Bnei-Baruch/vh-srv-orders/domain/billing"
	"github.com/Bnei-Baruch/vh-srv-orders/domain/pricing"
	"github.com/Bnei-Baruch/vh-srv-orders/events"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/accounting"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/keycloak"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/pelecard"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/priority"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/profiles"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/utils"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

var billingCmd = &cobra.Command{
	Use:   "billing",
	Short: "Recurring billing operations",
	Long:  "Commands for managing recurring billing operations",
}

var billingStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Run complete billing workflow",
	Long:  "Runs the complete billing workflow: flag orders, process muhlafim, and charge payments",
	Run:   runBillingStart,
}

var billingRetryPricingErrorsCmd = &cobra.Command{
	Use:   "retry-pricing-errors",
	Short: "Retry orders that failed pricing resolution",
	Long:  "Retries pricing resolution and charging for orders previously flagged as pricing_error. Does not re-run flag/muhlafim steps.",
	Run:   runBillingRetryPricingErrors,
}

var billingChargeScheduledCmd = &cobra.Command{
	Use:   "charge-scheduled",
	Short: "First charge of pay-at-course-end orders due today",
	Long:  "Charges scheduled orders (pay-at-course-end coupons) whose charge day has come. Run daily; does not flag, skip or run muhlafim.",
	Run:   runBillingChargeScheduled,
}

var billingReconcileCmd = &cobra.Command{
	Use:   "reconcile",
	Short: "Reconcile orders charged but not finalized in DB",
	Long: `Reads a log file for CHARGE_SUCCESS_DB_FAIL markers and retries FinalizeRenewal for each.
Use after a billing run that had post-payment DB failures.

Examples:
  orders billing reconcile --log-file /var/log/billing.log
  grep CHARGE_SUCCESS_DB_FAIL /var/log/billing.log | orders billing reconcile --log-file -`,
	Run: runBillingReconcile,
}

var billingReconcilePendingCmd = &cobra.Command{
	Use:   "reconcile-pending",
	Short: "Settle renewal charges whose outcome was unknown",
	Long: `Asks external_payments how each charge_pending renewal ended and finalizes it:
charged → paid and renewed; not charged → failed and back to torenew for the
next billing run; not settled yet → left held. Run it after billing start once
external_payments' own reconciliation has had time (--older-than).
With --dry-run it only reports; nothing is written.

Examples:
  orders billing reconcile-pending
  orders billing reconcile-pending --older-than 2h --dry-run`,
	Run: runBillingReconcilePending,
}

func init() {
	rootCmd.AddCommand(billingCmd)
	billingCmd.AddCommand(billingStartCmd)
	billingCmd.AddCommand(billingRetryPricingErrorsCmd)
	billingCmd.AddCommand(billingReconcileCmd)
	billingCmd.AddCommand(billingReconcilePendingCmd)
	billingCmd.AddCommand(billingChargeScheduledCmd)

	// Shared flags inherited by all billing subcommands
	billingCmd.PersistentFlags().Bool("dry-run", false, "Simulate payment gateway calls (no live charges); all DB operations are real")
	billingCmd.PersistentFlags().Int("max-workers", 5, "Maximum number of concurrent charge workers")

	// reconcile-specific flags
	billingReconcileCmd.Flags().String("log-file", "", "Path to log file with CHARGE_SUCCESS_DB_FAIL markers, or - for stdin")
	_ = billingReconcileCmd.MarkFlagRequired("log-file")

	billingReconcilePendingCmd.Flags().Duration("older-than", 30*time.Minute,
		"Only settle charges at least this old, so external_payments has reconciled them")

	// start-specific flags
	billingStartCmd.Flags().Int("month", 0, "Month (1-12), defaults to current month")
	billingStartCmd.Flags().Int("year", 0, "Year, defaults to current year")
	billingStartCmd.Flags().Bool("flags", true, "Clear all flags before processing")
	billingStartCmd.Flags().Bool("muhlafim", true, "Process muhlafim")
	billingStartCmd.Flags().Bool("charge", true, "Charge orders")
}

func runBillingStart(cmd *cobra.Command, args []string) {
	slog.Info("Running complete monthly billing workflow", slog.String("command", "billing start"))
	initBillingSentry("billing start")
	defer sentry.Flush(2 * time.Second)

	month, year, opts, err := parseFlagsBillingStart(cmd)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to parse flags", slog.Any("error", err))
	}

	billingService, cleanup, err := initChargeRun(opts.DryRun)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to initialize billing infrastructure", slog.Any("error", err))
	}
	defer cleanup()

	ctx := context.WithValue(context.Background(), common.CtxEventBuilder, new(BillingWorkflowEventBuilder))
	if err := billingService.RunBillingWorkflow(ctx, month, year, opts); err != nil {
		sentry.CaptureException(err)
		utils.FatalAfter(cleanup, "Billing workflow failed", slog.Any("error", err))
	}

	slog.Info("Billing workflow completed successfully")
}

func runBillingRetryPricingErrors(cmd *cobra.Command, args []string) {
	slog.Info("Retrying orders with pricing errors", slog.String("command", "billing retry-pricing-errors"))
	initBillingSentry("billing retry-pricing-errors")
	defer sentry.Flush(2 * time.Second)

	dryRun, maxWorkers, err := parseSharedBillingFlags(cmd)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to parse flags", slog.Any("error", err))
	}

	billingService, cleanup, err := initChargeRun(dryRun)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to initialize billing infrastructure", slog.Any("error", err))
	}
	defer cleanup()

	ctx := context.WithValue(context.Background(), common.CtxEventBuilder, new(BillingWorkflowEventBuilder))
	count, err := billingService.RetryPricingErrors(ctx, maxWorkers)
	if err != nil {
		sentry.CaptureException(err)
		utils.FatalAfter(cleanup, "Retry pricing errors failed", slog.Any("error", err))
	}

	slog.Info("Retry pricing errors completed successfully", slog.Int("orders_charged", count))
}

func runBillingReconcilePending(cmd *cobra.Command, args []string) {
	slog.Info("Settling charge_pending renewals", slog.String("command", "billing reconcile-pending"))
	initBillingSentry("billing reconcile-pending")
	defer sentry.Flush(2 * time.Second)

	dryRun, _, err := parseSharedBillingFlags(cmd)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to parse flags", slog.Any("error", err))
	}
	olderThan, err := cmd.Flags().GetDuration("older-than")
	if err != nil || olderThan < 0 {
		utils.LogFatal("Malformed --older-than", slog.Any("error", err))
	}
	if err := keycloakConfigError(); err != nil {
		utils.LogFatal("Missing configuration", slog.Any("error", err))
	}

	eventEmitter, ordersDB, cleanup, err := initBillingInfra()
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to initialize billing infrastructure", slog.Any("error", err))
	}
	defer cleanup()

	// Asks and finalizes only: no pricing and no charge, so neither is wired.
	billingService := billing.NewBillingService(ordersDB, pelecard.NewClient(), eventEmitter, nil, nil)
	ctx := context.WithValue(context.Background(), common.CtxEventBuilder, new(BillingWorkflowEventBuilder))
	result, err := billingService.ReconcilePendingCharges(ctx, olderThan, dryRun)
	if err != nil {
		sentry.CaptureException(err)
		utils.FatalAfter(cleanup, "reconcile-pending failed", slog.Any("error", err))
	}
	if result.Errors > 0 {
		sentry.CaptureMessage(fmt.Sprintf("billing reconcile-pending: %d of %d could not be settled", result.Errors, result.Checked))
	}
	// Still new or in-process at external_payments past --older-than: its own
	// reconciliation has not settled them, and they stay out of billing until
	// it does. Alerted so a hold does not sit unnoticed for weeks.
	if result.Unsettled > 0 {
		sentry.CaptureMessage(fmt.Sprintf("billing reconcile-pending: %d of %d still held, not settled at external_payments", result.Unsettled, result.Checked))
	}
	if result.Stranded > 0 {
		sentry.CaptureMessage(fmt.Sprintf("billing reconcile-pending: %d orders held charge_pending with no pending payment; settle by hand", result.Stranded))
	}
}

func runBillingChargeScheduled(cmd *cobra.Command, args []string) {
	slog.Info("Charging scheduled orders", slog.String("command", "billing charge-scheduled"))
	initBillingSentry("billing charge-scheduled")
	defer sentry.Flush(2 * time.Second)

	dryRun, maxWorkers, err := parseSharedBillingFlags(cmd)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to parse flags", slog.Any("error", err))
	}

	billingService, cleanup, err := initChargeRun(dryRun)
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to initialize billing infrastructure", slog.Any("error", err))
	}
	defer cleanup()

	ctx := context.WithValue(context.Background(), common.CtxEventBuilder, new(BillingWorkflowEventBuilder))
	count, err := billingService.ChargeScheduled(ctx, maxWorkers)
	if err != nil {
		sentry.CaptureException(err)
		utils.FatalAfter(cleanup, "Charge scheduled orders failed", slog.Any("error", err))
	}

	slog.Info("Charge scheduled orders completed", slog.Int("orders_charged", count))
}

func runBillingReconcile(cmd *cobra.Command, args []string) {
	slog.Info("Running billing reconciliation", slog.String("command", "billing reconcile"))
	initBillingSentry("billing reconcile")
	defer sentry.Flush(2 * time.Second)

	logFile, err := cmd.Flags().GetString("log-file")
	if err != nil {
		utils.LogFatal("malformed log-file flag", slog.Any("err", err))
	}

	var reader io.Reader
	if logFile == "-" {
		reader = os.Stdin
	} else {
		f, err := os.Open(logFile)
		if err != nil {
			utils.LogFatal("Failed to open log file", slog.String("path", logFile), slog.Any("err", err))
		}
		defer f.Close()
		reader = f
	}

	entries, err := billing.ParseReconcileEntries(reader)
	if err != nil {
		utils.LogFatal("Failed to parse log entries", slog.Any("err", err))
	}
	if len(entries) == 0 {
		slog.Info("No CHARGE_SUCCESS_DB_FAIL entries found in log")
		return
	}
	slog.Info("Parsed reconcile entries from log", slog.Int("count", len(entries)))

	eventEmitter, ordersDB, cleanup, err := initBillingInfra()
	if err != nil {
		sentry.CaptureException(err)
		utils.LogFatal("Failed to initialize billing infrastructure", slog.Any("error", err))
	}
	defer cleanup()

	billingService := billing.NewBillingService(ordersDB, nil, eventEmitter, nil, nil)
	ctx := context.WithValue(context.Background(), common.CtxEventBuilder, new(BillingWorkflowEventBuilder))
	result := billingService.Reconcile(ctx, entries)

	slog.Info("Reconciliation completed",
		slog.Int("total", result.Total),
		slog.Int("reconciled", result.Reconciled),
		slog.Int("already_reconciled", result.AlreadyReconciled),
		slog.Int("failed", result.Failed))

	if result.Failed > 0 {
		sentry.CaptureMessage(fmt.Sprintf("billing reconcile: %d/%d entries failed", result.Failed, result.Total))
	}
}

// BillingWorkflowEventBuilder builds events tagged with the billing workflow component and system actor.
type BillingWorkflowEventBuilder struct{}

func (b *BillingWorkflowEventBuilder) BuildEvent(eventType string, payload map[string]interface{}) events.Event {
	event := events.MakeEvent(eventType, payload)
	event.Component = events.ComponentBillingWorkflow
	event.Actor = events.ActorSystem
	return event
}

// initBillingSentry initializes Sentry with a synchronous transport tagged for the given command.
// Caller should defer sentry.Flush(2 * time.Second).
func initBillingSentry(commandName string) {
	sentryTransport := sentry.NewHTTPSyncTransport()
	sentryTransport.Timeout = 3 * time.Second
	if err := sentry.Init(sentry.ClientOptions{
		Release:     common.GitSHA,
		Environment: common.Config.Env,
		Transport:   sentryTransport,
		Tags:        map[string]string{"command": commandName},
	}); err != nil {
		utils.LogFatal("sentry.Init", slog.Any("err", err))
	}
}

// initBillingInfra creates the event emitter and database connection pool.
// The returned cleanup func closes both in the correct order; callers should defer it.
func initBillingInfra() (events.EventEmitter, *repo.OrdersDB, func(), error) {
	eventEmitter, err := events.CreateEmitter()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("events.CreateEmitter: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ordersDB, err := repo.NewOrdersDB(ctx, eventEmitter)
	if err != nil {
		events.CloseWithinBudget(eventEmitter)
		return nil, nil, nil, fmt.Errorf("repo.NewOrdersDB: %w", err)
	}

	cleanup := func() {
		ordersDB.Close()
		events.CloseWithinBudget(eventEmitter)
	}
	return eventEmitter, ordersDB, cleanup, nil
}

// validateChargeConfig checks everything a charging run needs before it runs.
//
// The credential is checked even for a dry run, which builds the same service
// and differs only in the executor — a dry run passing on a host without the
// secret would say the real run will work. And the muhlafim step's own check
// does not cover charging: retry-pricing-errors skips that step,
// --muhlafim=false disables it, and an empty window returns before it needs a
// token.
func validateChargeConfig() {
	if err := chargeConfigError(); err != nil {
		utils.LogFatal("chargeConfigError", slog.Any("err", err))
	}
}

// chargeConfigError is the check, split from the exit so it can be tested.
func chargeConfigError() error {
	// Joined, so one run names every missing setting, not only the first.
	return errors.Join(pricing.ValidateConfig(), keycloakConfigError())
}

// initChargeRun builds a charging BillingService for start,
// retry-pricing-errors and charge-scheduled. Everything that reads config or constructs an external
// client runs before initBillingInfra, while there is nothing to drain yet, so
// an exit there loses nothing. After it, chargeParts.service only assigns
// fields. The order lives here, not in each command, so a command cannot open
// the pool first.
func initChargeRun(dryRun bool) (*billing.BillingService, func(), error) {
	validateChargeConfig()
	parts := newChargeParts(dryRun)

	eventEmitter, ordersDB, cleanup, err := initBillingInfra()
	if err != nil {
		return nil, nil, err
	}
	return parts.service(ordersDB, eventEmitter), cleanup, nil
}

// chargeParts is the part of a charging BillingService that needs no
// database or event emitter.
type chargeParts struct {
	pelecardClient *pelecard.Client
	chargeExecutor pelecard.ChargeExecutor
	resolver       *pricing.PriceResolver
}

func newChargeParts(dryRun bool) chargeParts {
	pelecardClient := pelecard.NewClient()
	var chargeExecutor pelecard.ChargeExecutor = pelecardClient
	if dryRun {
		chargeExecutor = pelecard.NewDryRunChargeExecutor()
	}
	profileService := profiles.NewProfileServiceAPI(keycloak.NewClient())
	priorityClient := priority.NewClient()
	accountingClient := accounting.NewAccountingServiceAPI(keycloak.NewClient())
	accountingClient.SetCacheEnabled(true)
	resolver := pricing.NewPriceResolver(profileService, priorityClient, accountingClient, common.Config.QuickbooksCompanyID)
	return chargeParts{pelecardClient: pelecardClient, chargeExecutor: chargeExecutor, resolver: resolver}
}

// service runs after initBillingInfra, inside its callers' cleanup, so it
// only assigns fields: nothing here may exit.
func (p chargeParts) service(ordersDB *repo.OrdersDB, eventEmitter events.EventEmitter) *billing.BillingService {
	p.resolver.SetManualDiscountProvider(ordersDB)
	p.resolver.SetHHGrantProvider(ordersDB)
	p.resolver.SetCouponProvider(ordersDB)
	return billing.NewBillingService(ordersDB, p.pelecardClient, eventEmitter, p.resolver, p.chargeExecutor)
}

// parseSharedBillingFlags reads the dry-run and max-workers flags common to all charge commands.
func parseSharedBillingFlags(cmd *cobra.Command) (dryRun bool, maxWorkers int, err error) {
	dryRun, err = cmd.Flags().GetBool("dry-run")
	if err != nil {
		return false, 0, fmt.Errorf("malformed dry-run flag: %w", err)
	}
	maxWorkers, err = cmd.Flags().GetInt("max-workers")
	if err != nil {
		return false, 0, fmt.Errorf("malformed max-workers flag: %w", err)
	}
	if maxWorkers <= 0 {
		return false, 0, fmt.Errorf("max-workers must be greater than 0, got: %d", maxWorkers)
	}
	return dryRun, maxWorkers, nil
}

func parseFlagsBillingStart(cmd *cobra.Command) (int, int, *billing.WorkflowOptions, error) {
	now := time.Now()
	month := int(now.Month())
	year := now.Year()

	if cmd.Flags().Changed("month") {
		m, err := cmd.Flags().GetInt("month")
		if err != nil {
			return 0, 0, nil, fmt.Errorf("malformed month flag: %w", err)
		}
		if m >= 1 && m <= 12 {
			month = m
		} else {
			return 0, 0, nil, fmt.Errorf("month must be between 1 and 12, got: %d", m)
		}
	}

	if cmd.Flags().Changed("year") {
		y, err := cmd.Flags().GetInt("year")
		if err != nil {
			return 0, 0, nil, fmt.Errorf("malformed year flag: %w", err)
		}
		if y < 2026 || y > year {
			return 0, 0, nil, fmt.Errorf("year must be between 2026 and %d", year)
		}
		year = y
	}

	flags, err := cmd.Flags().GetBool("flags")
	if err != nil {
		return 0, 0, nil, fmt.Errorf("malformed flags flag: %w", err)
	}
	muhlafim, err := cmd.Flags().GetBool("muhlafim")
	if err != nil {
		return 0, 0, nil, fmt.Errorf("malformed muhlafim flag: %w", err)
	}
	charge, err := cmd.Flags().GetBool("charge")
	if err != nil {
		return 0, 0, nil, fmt.Errorf("malformed charge flag: %w", err)
	}

	dryRun, maxWorkers, err := parseSharedBillingFlags(cmd)
	if err != nil {
		return 0, 0, nil, err
	}

	return month, year, &billing.WorkflowOptions{
		Flags:      flags,
		Muhlafim:   muhlafim,
		Charge:     charge,
		DryRun:     dryRun,
		MaxWorkers: maxWorkers,
	}, nil
}
