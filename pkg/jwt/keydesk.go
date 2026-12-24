package jwt

import (
	"crypto"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type KeydeskTokenOptions struct {
	// if Issuer is empty, all issuers are allowed
	Issuer string
	// if Subject is empty, all subjects are allowed
	Subject string
	// if Audience is empty, all audiences are allowed
	Audience []string

	// My IP address, used to verify the token
	ExternalIP string

	// URL to the VIP service, used to verify the token
	VipURL string

	// URL to the PRO service, carried in the token for PRO brigades
	ProURL string

	SigningMethod jwt.SigningMethod
}

type KeydeskTokenIssuer struct {
	key   crypto.PrivateKey
	keyId string

	options KeydeskTokenOptions
}

type KeydeskTokenClaims struct {
	jwt.RegisteredClaims

	Vip        bool   `json:"vip"`
	Pro        bool   `json:"pro,omitempty"`       // PRO features on (state trial or paid)
	ProState   string `json:"pro_state,omitempty"` // trial | paid | expired | cancelled; absent = never PRO
	ProUntil   string `json:"pro_until,omitempty"` // RFC 3339 end of the current trial or paid period, when known
	ExternalIP string `json:"external_ip,omitempty"`
	VipURL     string `json:"vip_url,omitempty"`
	ProURL     string `json:"pro_url,omitempty"`
	Country    string `json:"country,omitempty"` // keydesk look; the web falls back to the default when absent
}

var (
	ErrExternalIPMismatch = errors.New("external IP mismatch")
	ErrInvalidVIP         = errors.New("invalid VIP status")
)

func NewKeydeskTokenIssuer(key crypto.PrivateKey, keyId string, options KeydeskTokenOptions) KeydeskTokenIssuer {
	return KeydeskTokenIssuer{
		key:   key,
		keyId: keyId,

		options: options,
	}
}

func (i KeydeskTokenIssuer) IsNil() bool {
	return i.key == nil
}

// VipURL - the vip_url claim value.
func (i KeydeskTokenIssuer) VipURL() string {
	return i.options.VipURL
}

// Subject - the sub claim value (the brigade's partner user id).
func (i KeydeskTokenIssuer) Subject() string {
	return i.options.Subject
}

// WithSubject - the same issuer speaking for another partner user id (a
// brigade bound to a billing user that is not its own obfuscated id).
func (i KeydeskTokenIssuer) WithSubject(subject string) KeydeskTokenIssuer {
	i.options.Subject = subject

	return i
}

// ClockSkewAllowance - nbf/iat are backdated by this much; exp is not.
const ClockSkewAllowance = time.Minute

func (i KeydeskTokenIssuer) CreateToken(ttl time.Duration, vip bool) KeydeskTokenClaims {
	now := time.Now()
	issued := now.Add(-ClockSkewAllowance)

	return KeydeskTokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    i.options.Issuer,
			Subject:   i.options.Subject,
			Audience:  i.options.Audience,
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			NotBefore: jwt.NewNumericDate(issued),
			IssuedAt:  jwt.NewNumericDate(issued),
			ID:        uuid.New().String(),
		},
		ExternalIP: i.options.ExternalIP,
		Vip:        vip,
		VipURL:     i.options.VipURL,
	}
}

// ProTokenClaims - the PRO state of the brigade as the node knows it (the
// ministry decides, see keydesk/storage/pro.go).
type ProTokenClaims struct {
	Active bool
	State  string
	Until  time.Time
}

// CreateTokenWithPro - same as CreateToken, but also carries the PRO state.
// Kept as a separate method so existing CreateToken callers stay untouched.
func (i KeydeskTokenIssuer) CreateTokenWithPro(ttl time.Duration, vip bool, pro ProTokenClaims) KeydeskTokenClaims {
	claims := i.CreateToken(ttl, vip)
	claims.Pro = pro.Active
	claims.ProState = pro.State

	if !pro.Until.IsZero() {
		claims.ProUntil = pro.Until.UTC().Format(time.RFC3339)
	}

	if pro.Active {
		claims.ProURL = i.options.ProURL
	}

	return claims
}

func (i KeydeskTokenIssuer) SetExternalIP(externalIP string) KeydeskTokenIssuer {
	i.options.ExternalIP = externalIP
	return i
}

func (i KeydeskTokenIssuer) Sign(claims KeydeskTokenClaims) (string, error) {
	token := jwt.NewWithClaims(i.options.SigningMethod, claims)
	token.Header["kid"] = i.keyId

	return token.SignedString(i.key)
}

type KeydeskTokenAuthorizer struct {
	key     crypto.PublicKey
	options KeydeskTokenOptions
}

func NewKeydeskTokenAuthorizer(key crypto.PublicKey, options KeydeskTokenOptions) KeydeskTokenAuthorizer {
	return KeydeskTokenAuthorizer{key: key, options: options}
}

func (a KeydeskTokenAuthorizer) IsNil() bool {
	return a.key == nil
}

func (a KeydeskTokenAuthorizer) Validate(tokenStr string) (KeydeskTokenClaims, error) {
	var claims KeydeskTokenClaims
	token, err := jwt.ParseWithClaims(
		tokenStr,
		&claims,
		func(token *jwt.Token) (any, error) {
			if token.Method.Alg() != a.options.SigningMethod.Alg() {
				return nil, ErrUnexpectedSigningMethod
			}

			return a.key, nil
		},
	)
	if err != nil {
		return KeydeskTokenClaims{}, fmt.Errorf("%w: %w", ErrTokenInvalid, err)
	}

	if !token.Valid {
		return KeydeskTokenClaims{}, ErrTokenInvalid
	}

	return claims, nil
}

func (a KeydeskTokenAuthorizer) Authorize(claims KeydeskTokenClaims, externalIP string, vip bool) error {
	if err := checkTimeLimits(claims.NotBefore, claims.ExpiresAt); err != nil {
		return err
	}

	if claims.Issuer != a.options.Issuer {
		return ErrMissingScopes
	}

	if claims.Subject != a.options.Subject {
		return ErrUserUnknown
	}

	if claims.ExternalIP != a.options.ExternalIP {
		return ErrMissingScopes
	}

	for _, aud := range a.options.Audience {
		if !slices.Contains(claims.Audience, aud) {
			return ErrMissingScopes
		}
	}
	return nil
}
