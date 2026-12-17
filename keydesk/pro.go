package keydesk

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/go-openapi/runtime/middleware"
	"github.com/go-openapi/strfmt"
	"github.com/go-openapi/swag"
	"github.com/vpngen/keydesk/gen/models"
	"github.com/vpngen/keydesk/gen/restapi/operations"
	"github.com/vpngen/keydesk/keydesk/storage"
)

// PRO per-key operations. All of them are allowed only for PRO brigades, so
// free and VIP brigades are not affected by this API surface at all. The PRO
// state itself is decided by the ministry and set through turnon-pro; prices
// and invoices live there too, the node keeps only the brigadier's own
// annotations and the analytics ledger.

// logProLedger - record PRO events in the brigade ledger. Never fails the
// request: the ledger feeds analytics, not the key itself.
func logProLedger(db *storage.BrigadeStorage, events ...storage.ProLedgerEvent) {
	if err := db.EnsureProLedger(); err != nil {
		fmt.Fprintf(os.Stderr, "pro ledger: ensure: %s\n", err)

		return
	}

	if err := db.AppendProLedger(events...); err != nil {
		fmt.Fprintf(os.Stderr, "pro ledger: append: %s\n", err)
	}
}

// UpdateUserPro - partial update of the brigadier's key annotations
// (label / note / sold-for).
func UpdateUserPro(db *storage.BrigadeStorage, params operations.PatchUserUserIDProParams, principal interface{}) middleware.Responder {
	if !db.IsPRO() {
		return operations.NewPatchUserUserIDProForbidden()
	}

	meta := storage.UserProMeta{
		Label:   params.Body.Label,
		Note:    params.Body.Note,
		SoldFor: params.Body.SoldForCents,
	}

	// The sale price is the «paying user» signal for analytics: remember the
	// previous value to log only real changes.
	var prevSold int64
	if meta.SoldFor != nil {
		if sold, err := db.ProSold(params.UserID); err == nil {
			prevSold = sold
		}
	}

	if err := db.UpdateUserProMeta(params.UserID, meta); err != nil {
		fmt.Fprintf(os.Stderr, "Update user pro meta: %s: %s\n", params.UserID, err)

		if errors.Is(err, storage.ErrUserNotFound) {
			return operations.NewPatchUserUserIDProNotFound()
		}

		return operations.NewPatchUserUserIDProInternalServerError()
	}

	if meta.SoldFor != nil && *meta.SoldFor != prevSold {
		if *meta.SoldFor > 0 {
			logProLedger(db, storage.ProLedgerEvent{Type: storage.ProEvPriceSet, UserID: params.UserID, Cents: *meta.SoldFor})
		} else {
			logProLedger(db, storage.ProLedgerEvent{Type: storage.ProEvPriceCleared, UserID: params.UserID})
		}
	}

	return operations.NewPatchUserUserIDProOK()
}

// GetProAnalytics - the analytics page: paying audience, renewals and
// recommendations folded from the ledger and the current keys (see
// storage/proanalytics.go). Backfills the ledger on first call.
func GetProAnalytics(db *storage.BrigadeStorage, params operations.GetProAnalyticsParams, principal interface{}) middleware.Responder {
	if !db.IsPRO() {
		return operations.NewGetProAnalyticsForbidden()
	}

	if err := db.EnsureProLedger(); err != nil {
		fmt.Fprintf(os.Stderr, "Get pro analytics: ensure ledger: %s\n", err)

		return operations.NewGetProAnalyticsInternalServerError()
	}

	stats, err := db.ProAnalytics(time.Now().UTC(), db.ProAnalyticsConfig())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Get pro analytics: %s\n", err)

		return operations.NewGetProAnalyticsInternalServerError()
	}

	return operations.NewGetProAnalyticsOK().WithPayload(proAnalyticsPayload(stats))
}

func proRecommendationPayload(r storage.ProRecommendation) *models.ProRecommendation {
	ids := r.IDs
	if ids == nil {
		ids = []string{}
	}

	return &models.ProRecommendation{Count: swag.Int64(int64(r.Count)), IDs: ids}
}

func proAnalyticsPayload(stats storage.ProAnalytics) *models.ProAnalytics {
	start := strfmt.DateTime(stats.Period.Start)
	end := strfmt.DateTime(stats.Period.End)

	payload := &models.ProAnalytics{
		Period: &models.ProAnalyticsPeriod{
			Start: &start,
			End:   &end,
			Index: swag.Int64(int64(stats.Period.Index)),
		},
		Economics: &models.ProAnalyticsEconomics{
			ExpectedRevenueCents: swag.Int64(stats.Economics.ExpectedRevenueCents),
		},
		PaidUsers: &models.ProAnalyticsPaidUsers{
			Active:              swag.Int64(int64(stats.PaidUsers.Active)),
			New:                 swag.Int64(int64(stats.PaidUsers.New)),
			StoppedPaying:       swag.Int64(int64(stats.PaidUsers.StoppedPaying)),
			NetGrowth:           swag.Int64(int64(stats.PaidUsers.NetGrowth)),
			AverageSellingCents: swag.Int64(stats.PaidUsers.AverageSellingCents),
		},
		Renewals: &models.ProAnalyticsRenewals{
			Status:   swag.String(stats.Renewals.Status),
			Eligible: swag.Int64(int64(stats.Renewals.Eligible)),
			Renewed:  swag.Int64(int64(stats.Renewals.Renewed)),
			RatePct:  swag.Int64(int64(stats.Renewals.RatePct)),
			Good:     swag.Bool(stats.Renewals.Good),
		},
		Recommendations: &models.ProAnalyticsRecommendations{
			NotRenewed:   proRecommendationPayload(stats.Recommendations.NotRenewed),
			InactivePaid: proRecommendationPayload(stats.Recommendations.InactivePaid),
		},
		Thresholds: &models.ProAnalyticsThresholds{
			InactiveDays:   swag.Int64(int64(stats.Config.InactiveDays)),
			GoodRenewalPct: swag.Int64(int64(stats.Config.GoodRenewalPct)),
		},
		Months: make([]*models.ProAnalyticsMonthsItems0, 0, len(stats.Months)),
	}

	if stats.Renewals.ChangePp != nil {
		payload.Renewals.ChangePp = swag.Int64(int64(*stats.Renewals.ChangePp))
	}

	if !stats.LedgerSince.IsZero() {
		since := strfmt.DateTime(stats.LedgerSince)
		payload.LedgerSince = &since
	}

	for _, m := range stats.Months {
		payload.Months = append(payload.Months, &models.ProAnalyticsMonthsItems0{
			Month:         swag.String(m.Month),
			Available:     swag.Bool(m.Available),
			Reconstructed: m.Reconstructed,
			ExpectedCents: m.ExpectedCents,
		})
	}

	return payload
}
