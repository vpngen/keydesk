package storage

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// PRO of a brigade is decided by the ministry (brigadier_pro, ckpro) and
// relayed through the realm as `proon` / `prooff` to turnon-pro, which calls
// SetProState. The node stores what it was told and acts on it:
//
//   - trial, paid: PRO features on (Brigade.PRO = 1);
//   - expired, cancelled: PRO features off; the state and the end date stay
//     so the keydesk can tell the brigadier what happened and offer a renewal;
//   - "" (none): never was PRO, or switched off without a trace.
//
// Free and VIP brigades never get any of these fields populated.
const (
	ProStateNone      = ""
	ProStateTrial     = "trial"
	ProStatePaid      = "paid"
	ProStateExpired   = "expired"
	ProStateCancelled = "cancelled"
)

// IsProStateActive - the states that switch the PRO features on.
func IsProStateActive(state string) bool {
	return state == ProStateTrial || state == ProStatePaid
}

// NormalizeProState - lower-case and validate a state given on the command line.
func NormalizeProState(state string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(state))

	switch s {
	case ProStateNone, ProStateTrial, ProStatePaid, ProStateExpired, ProStateCancelled:
		return s, nil
	default:
		return "", fmt.Errorf("unknown pro state %q", state)
	}
}

// ProStatus - what the node knows about the brigade's PRO.
type ProStatus struct {
	Active      bool      // PRO features are on (trial or paid)
	State       string    // one of the ProState* values
	Until       time.Time // end of the current trial or paid period; zero = open-ended or unknown
	Since       time.Time // first activation
	BillingUser string    // the partner user the brigade lives on when not its own id (proon -user); "" = own id
}

// SetProState - store the PRO state the ministry decided (mirror of SetVIP):
// an active state turns the features on, any other turns them off. The
// monthly quotas of the keys are capped at the brigade default on every call,
// so nothing a retired PRO feature granted outlives it.
func (db *BrigadeStorage) SetProState(state string, until time.Time) error {
	state, err := NormalizeProState(state)
	if err != nil {
		return err
	}

	f, brigade, err := db.OpenDbToModify()
	if err != nil {
		return fmt.Errorf("open to modify: %w", err)
	}
	defer f.Close()

	active := IsProStateActive(state)

	// (Re)activation after a break anchors a new subscription.
	if active && (atomic.LoadInt64(&brigade.PRO) == 0 || brigade.ProSince.IsZero()) {
		brigade.ProSince = time.Now().UTC()
	}

	switch active {
	case true:
		atomic.StoreInt64(&brigade.PRO, 1)
	default:
		atomic.StoreInt64(&brigade.PRO, 0)
	}

	brigade.ProState = state
	brigade.ProUntil = time.Time{}

	if !until.IsZero() {
		brigade.ProUntil = until.UTC()
	}

	capMonthlyQuotas(brigade, uint64(db.MonthlyQuotaRemaining))

	if err := f.Commit(brigade); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

// SetProBillingUser - store the partner user the brigade lives on (the
// ministry's proon relay passes -user for a brigade bound to another billing
// user, nothing for one on its own id, which clears it). The socket keys
// source lists the partner's goods under this user instead of the brigade's
// own obfuscated id.
func (db *BrigadeStorage) SetProBillingUser(user string) error {
	f, brigade, err := db.OpenDbToModify()
	if err != nil {
		return fmt.Errorf("open to modify: %w", err)
	}

	defer f.Close()

	brigade.ProBillingUser = user

	if err := f.Commit(brigade); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

// SetPRO - turn PRO on (open-ended paid) or off (no trace). Kept for
// `createbrigade -pro` and as the shape SetVIP has.
func (db *BrigadeStorage) SetPRO(pro bool) error {
	if pro {
		return db.SetProState(ProStatePaid, time.Time{})
	}

	return db.SetProState(ProStateNone, time.Time{})
}

// IsPRO - check the PRO flag of the brigade (mirror of IsVIP).
func (db *BrigadeStorage) IsPRO() bool {
	f, brigade, err := db.openWithReading()
	if err != nil {
		return false
	}
	defer f.Close()

	if brigade == nil {
		return false
	}

	pro := atomic.LoadInt64(&brigade.PRO)

	return pro > 0
}

// ProStatus - the PRO state of the brigade for the token and the tools. A
// brigade switched on before states existed reports "paid".
func (db *BrigadeStorage) ProStatus() ProStatus {
	f, brigade, err := db.openWithReading()
	if err != nil {
		return ProStatus{}
	}
	defer f.Close()

	if brigade == nil {
		return ProStatus{}
	}

	status := ProStatus{
		Active:      atomic.LoadInt64(&brigade.PRO) > 0,
		State:       brigade.ProState,
		Until:       brigade.ProUntil,
		Since:       brigade.ProSince,
		BillingUser: brigade.ProBillingUser,
	}

	if status.Active && !IsProStateActive(status.State) {
		status.State = ProStatePaid
	}

	return status
}

// capMonthlyQuotas - no key keeps more monthly traffic than the brigade
// default (retired PRO tiers used to grant more). Skipped when the storage
// has no default configured.
func capMonthlyQuotas(brigade *Brigade, quota uint64) {
	if quota == 0 {
		return
	}

	for _, user := range brigade.Users {
		if user.Quotas.LimitMonthlyRemaining > quota {
			user.Quotas.LimitMonthlyRemaining = quota
		}
	}
}

// UserProMeta - partial update of the brigadier's own key annotations.
// Nil fields are left untouched.
type UserProMeta struct {
	Label   *string
	Note    *string
	SoldFor *int64
}

// UpdateUserProMeta - update label/note/sold-for of a key.
func (db *BrigadeStorage) UpdateUserProMeta(id string, meta UserProMeta) error {
	f, data, err := db.openWithReading()
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}

	defer f.Close()

	user := findUserByID(data, id)
	if user == nil {
		return fmt.Errorf("%w: %s", ErrUserNotFound, id)
	}

	if meta.Label != nil {
		user.ProLabel = *meta.Label
	}

	if meta.Note != nil {
		user.ProNote = *meta.Note
	}

	if meta.SoldFor != nil {
		user.ProSoldFor = *meta.SoldFor
	}

	if err := commitBrigade(f, data); err != nil {
		return fmt.Errorf("save: %w", err)
	}

	return nil
}

// ProSold - the current sale price of a key (for ledger diffs).
func (db *BrigadeStorage) ProSold(id string) (int64, error) {
	f, data, err := db.openWithReading()
	if err != nil {
		return 0, fmt.Errorf("db: %w", err)
	}

	defer f.Close()

	user := findUserByID(data, id)
	if user == nil {
		return 0, fmt.Errorf("%w: %s", ErrUserNotFound, id)
	}

	return user.ProSoldFor, nil
}

// SetUserProConfigs - persist the ready-to-use access strings of a key
// (called at creation time, PRO brigades only).
func (db *BrigadeStorage) SetUserProConfigs(id string, configs map[string]string) error {
	if len(configs) == 0 {
		return nil
	}

	f, data, err := db.openWithReading()
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}

	defer f.Close()

	user := findUserByID(data, id)
	if user == nil {
		return fmt.Errorf("%w: %s", ErrUserNotFound, id)
	}

	user.ProConfigs = configs

	if err := commitBrigade(f, data); err != nil {
		return fmt.Errorf("save: %w", err)
	}

	return nil
}

func findUserByID(data *Brigade, id string) *User {
	for _, u := range data.Users {
		if u.UserID.String() == id {
			return u
		}
	}

	return nil
}

// ProNetworkKeyMeta - the brigadier's own annotations of a PRO network key
// (a partner good). The key itself lives at the partner and is listed by
// GET /pro/network-keys; the node only remembers what the brigadier called it.
type ProNetworkKeyMeta struct {
	Label   string `json:"label,omitempty"`
	Note    string `json:"note,omitempty"`
	SoldFor int64  `json:"sold_for,omitempty"` // brigadier's sale price, euro cents
	// A switch-off asked from the keydesk (DELETE /pro/network-keys/{id},
	// decision 39): when, and what the key was (kind, the partner's expiry)
	// so the invoice estimate still bills the days it lived once the partner
	// has dropped it from the list. RFC 3339 UTC.
	Kind              string `json:"kind,omitempty"`
	ExpiresAt         string `json:"expires_at,omitempty"`
	RevokeRequestedAt string `json:"revoke_requested_at,omitempty"`
}

// NetworkKeyMetaUpdate - partial update; nil fields are left untouched.
type NetworkKeyMetaUpdate struct {
	Label             *string
	Note              *string
	SoldFor           *int64
	Kind              *string
	ExpiresAt         *string
	RevokeRequestedAt *string
}

// ProNetworkKeysMeta - all annotations of the PRO network keys, by good id.
func (db *BrigadeStorage) ProNetworkKeysMeta() (map[string]ProNetworkKeyMeta, error) {
	f, data, err := db.openWithReading()
	if err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}

	defer f.Close()

	out := make(map[string]ProNetworkKeyMeta, len(data.ProNetworkKeys))
	for id, meta := range data.ProNetworkKeys {
		out[id] = meta
	}

	return out, nil
}

// UpdateProNetworkKeyMeta - set the label / note of a PRO network key; an
// entry with nothing left is removed. The caller checks that the good id is
// one of the brigade's keys.
func (db *BrigadeStorage) UpdateProNetworkKeyMeta(goodID string, upd NetworkKeyMetaUpdate) error {
	f, data, err := db.openWithReading()
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}

	defer f.Close()

	if data.ProNetworkKeys == nil {
		data.ProNetworkKeys = map[string]ProNetworkKeyMeta{}
	}

	meta := data.ProNetworkKeys[goodID]

	if upd.Label != nil {
		meta.Label = *upd.Label
	}

	if upd.Note != nil {
		meta.Note = *upd.Note
	}

	if upd.SoldFor != nil {
		meta.SoldFor = *upd.SoldFor
	}

	if upd.Kind != nil {
		meta.Kind = *upd.Kind
	}

	if upd.ExpiresAt != nil {
		meta.ExpiresAt = *upd.ExpiresAt
	}

	if upd.RevokeRequestedAt != nil {
		meta.RevokeRequestedAt = *upd.RevokeRequestedAt
	}

	if meta == (ProNetworkKeyMeta{}) {
		delete(data.ProNetworkKeys, goodID)
	} else {
		data.ProNetworkKeys[goodID] = meta
	}

	if err := commitBrigade(f, data); err != nil {
		return fmt.Errorf("save: %w", err)
	}

	return nil
}
