package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

// The cookies that carry the tokens.
const (
	AccessTokenCookie  = "access-token"
	RefreshTokenCookie = "refresh-token"
	cookiePath         = "/"
)

const (
	// accessTokenTTL is how long an access token is valid.
	accessTokenTTL = 30 * time.Minute
	// refreshTokenTTL is how long a refresh token is valid: as long as the browser keeps its cookie, so that a session
	// outlives its access token. Each refresh issues a new one.
	refreshTokenTTL = refreshCookieMaxAge
	// accessCookieMaxAge and refreshCookieMaxAge are how long browsers keep the cookies.
	accessCookieMaxAge  = 30 * time.Minute
	refreshCookieMaxAge = 48 * time.Hour
	// bcryptCost is the cost of password hashes.
	bcryptCost = 10
	// minPasswordLength is the shortest password an account may have.
	minPasswordLength = 8
	// PasswordResetTTL is how long a password reset link works.
	PasswordResetTTL = 30 * time.Minute
)

// The prefixes of the Redis keys of the gateway's state. Every key the gateway keeps starts with keyPrefix.
const (
	keyPrefix              = "gateway:"
	tokenVersionKeyPrefix  = "token-version"
	refreshSessionPrefix   = "refresh"
	passwordResetKeyPrefix = "password-reset"
	rateLimitKeyPrefix     = "ratelimit"
)

func redisKey(prefix, key string) string { return keyPrefix + prefix + ":" + key }

// errInvalidToken is a token that is missing, malformed, expired or signed otherwise.
var errInvalidToken = errors.New("invalid token")

// accessClaims are the claims of an access token: its account (also the subject) and the account's token version.
type accessClaims struct {
	User    string `json:"user"`
	Version int64  `json:"ver"`
	jwt.RegisteredClaims
}

// refreshClaims are the claims of a refresh token: its account (the subject), its session (fam), itself (jti) and the
// account's token version. No email or other personal data.
type refreshClaims struct {
	Session string `json:"fam"`
	Version int64  `json:"ver"`
	jwt.RegisteredClaims
}

// signer signs and verifies the tokens of one kind (access or refresh), with HS256.
type signer struct {
	ttl      time.Duration
	secret   []byte
	issuer   string
	audience string
	parser   *jwt.Parser
}

func newSigner(secret, issuer, audience string, ttl time.Duration) *signer {
	options := []jwt.ParserOption{jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired()}
	if issuer != "" {
		options = append(options, jwt.WithIssuer(issuer))
	}

	if audience != "" {
		options = append(options, jwt.WithAudience(audience))
	}

	return &signer{ttl: ttl, secret: []byte(secret), issuer: issuer, audience: audience, parser: jwt.NewParser(options...)}
}

// registered are the standard claims of a new token.
func (s *signer) registered(subject, id string, now time.Time) jwt.RegisteredClaims {
	claims := jwt.RegisteredClaims{
		Subject:   subject,
		ID:        id,
		Issuer:    s.issuer,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(s.ttl)),
	}

	if s.audience != "" {
		claims.Audience = jwt.ClaimStrings{s.audience}
	}

	return claims
}

func (s *signer) sign(claims jwt.Claims) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
}

func (s *signer) verify(token string, claims jwt.Claims) error {
	if token == "" {
		return errInvalidToken
	}

	if _, err := s.parser.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return s.secret, nil }); err != nil {
		return fmt.Errorf("%w: %w", errInvalidToken, err)
	}

	return nil
}

// sessionTokens are the tokens of a session.
type sessionTokens struct {
	AccessToken  string
	RefreshToken string
}

// refreshSession is what a valid refresh token identifies.
type refreshSession struct {
	User    *User
	Session string
	TokenID string
	Version int64
}

// Moves a session to its next token, only if the token presented is its current one. Any other token of the session
// is one that was already used: a copy, possibly stolen, so the whole session is revoked.
var rotateScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if current == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
  return 1
end
if current then redis.call('DEL', KEYS[1]) end
return 0
`)

// Auth issues, rotates and revokes sessions.
//
// A login starts a session (the refresh token's fam claim), which holds in Redis the id (jti) of its one valid
// refresh token: refreshing replaces it, logging out deletes it, and a token used twice ends the session. Each account
// has a token version (the ver claim of its tokens), which starts at 0 and only has a key once raised: raising it
// revokes every token issued before, on every replica.
type Auth struct {
	redis   redis.UniversalClient
	access  *signer
	refresh *signer
	now     func() time.Time
}

// NewAuth is the auth of a gateway with this configuration.
func NewAuth(client redis.UniversalClient, config Config) *Auth {
	return &Auth{
		redis:   client,
		access:  newSigner(config.AccessTokenSecret, config.JWTIssuer, config.JWTAudience, accessTokenTTL),
		refresh: newSigner(config.RefreshTokenSecret, config.JWTIssuer, config.JWTAudience, refreshTokenTTL),
		now:     time.Now,
	}
}

// TokenVersion is the account's current token version.
func (a *Auth) TokenVersion(ctx context.Context, userID string) (int64, error) {
	version, err := a.redis.Get(ctx, redisKey(tokenVersionKeyPrefix, userID)).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}

	return version, err
}

// isCurrentVersion is whether a token's version is still the account's.
func (a *Auth) isCurrentVersion(ctx context.Context, userID string, version int64) (bool, error) {
	current, err := a.TokenVersion(ctx, userID)

	return current == version, err
}

// revokeAll raises the account's token version, revoking every token, and returns the version of new tokens. The key
// does not expire: if it did, the version would go back to 0 while tokens with the higher one were still in use.
func (a *Auth) revokeAll(ctx context.Context, userID string) (int64, error) {
	return a.redis.Incr(ctx, redisKey(tokenVersionKeyPrefix, userID)).Result()
}

// VerifyAccessToken is the account and version of a valid access token.
func (a *Auth) VerifyAccessToken(ctx context.Context, token string) (string, error) {
	var claims accessClaims
	if err := a.access.verify(token, &claims); err != nil {
		return "", err
	}

	current, err := a.isCurrentVersion(ctx, claims.Subject, claims.Version)
	if err != nil {
		return "", err
	}

	if !current {
		return "", errInvalidToken
	}

	return claims.Subject, nil
}

// verifyRefreshToken is the session of a valid refresh token, with its account's id only (User holds the id).
func (a *Auth) verifyRefreshToken(ctx context.Context, token string) (*refreshClaims, error) {
	var claims refreshClaims
	if err := a.refresh.verify(token, &claims); err != nil {
		return nil, err
	}

	if claims.Session == "" || claims.ID == "" {
		return nil, errInvalidToken
	}

	current, err := a.isCurrentVersion(ctx, claims.Subject, claims.Version)
	if err != nil {
		return nil, err
	}

	if !current {
		return nil, errInvalidToken
	}

	return &claims, nil
}

func (a *Auth) accessToken(userID string, version int64) (string, error) {
	return a.access.sign(accessClaims{User: userID, Version: version, RegisteredClaims: a.access.registered(userID, "", a.now())})
}

// refreshToken signs a new refresh token of the session, and returns it with its id and how long it is valid.
func (a *Auth) refreshToken(userID, session string, version int64) (string, string, time.Duration, error) {
	id := uuid.NewString()
	now := a.now()
	claims := refreshClaims{Session: session, Version: version, RegisteredClaims: a.refresh.registered(userID, id, now)}

	token, err := a.refresh.sign(claims)

	return token, id, claims.ExpiresAt.Sub(now), err
}

// StartSession starts a session at login under version, the account's token version read before its password was
// checked: a password reset that changes the password meanwhile, and then revokes, revokes this session too.
func (a *Auth) StartSession(ctx context.Context, userID string, version int64) (sessionTokens, error) {
	session := uuid.NewString()

	refreshToken, tokenID, ttl, err := a.refreshToken(userID, session, version)
	if err != nil {
		return sessionTokens{}, err
	}

	if err := a.redis.Set(ctx, redisKey(refreshSessionPrefix, session), tokenID, ttl).Err(); err != nil {
		return sessionTokens{}, err
	}

	accessToken, err := a.accessToken(userID, version)

	return sessionTokens{AccessToken: accessToken, RefreshToken: refreshToken}, err
}

// RevokeAllSessions revokes every session and access token of the account, and starts a new session for the caller:
// a change of email or password signs out every other device, but not the one that made it.
func (a *Auth) RevokeAllSessions(ctx context.Context, userID string) (sessionTokens, error) {
	version, err := a.revokeAll(ctx, userID)
	if err != nil {
		return sessionTokens{}, err
	}

	return a.StartSession(ctx, userID, version)
}

// RevokeSessions revokes every session and access token of the account: no one stays signed in.
func (a *Auth) RevokeSessions(ctx context.Context, userID string) error {
	_, err := a.revokeAll(ctx, userID)

	return err
}

// RotateSession replaces the refresh token presented with a new one. It returns false, and revokes the session, if
// the token had already been replaced: refresh tokens are single use.
func (a *Auth) RotateSession(ctx context.Context, session *refreshSession) (sessionTokens, bool, error) {
	// Under the version the token was checked against, so that a revocation in between still revokes the new token
	refreshToken, tokenID, ttl, err := a.refreshToken(session.User.ID, session.Session, session.Version)
	if err != nil {
		return sessionTokens{}, false, err
	}

	rotated, err := rotateScript.Run(ctx, a.redis, []string{redisKey(refreshSessionPrefix, session.Session)}, session.TokenID, tokenID, ttl.Milliseconds()).Int()
	if err != nil || rotated != 1 {
		return sessionTokens{}, false, err
	}

	accessToken, err := a.accessToken(session.User.ID, session.Version)

	return sessionTokens{AccessToken: accessToken, RefreshToken: refreshToken}, err == nil, err
}

// EndSession revokes the session of a refresh token, at logout. An invalid or expired token has nothing to revoke.
func (a *Auth) EndSession(ctx context.Context, refreshToken string) error {
	var claims refreshClaims
	if err := a.refresh.verify(refreshToken, &claims); err != nil || claims.Session == "" {
		return nil //nolint:nilerr // nothing to revoke
	}

	return a.redis.Del(ctx, redisKey(refreshSessionPrefix, claims.Session)).Err()
}

// setAuthCookies sets the cookies of a session.
func setAuthCookies(w http.ResponseWriter, tokens sessionTokens, secure bool) {
	setAuthCookie(w, AccessTokenCookie, tokens.AccessToken, accessCookieMaxAge, secure)
	setAuthCookie(w, RefreshTokenCookie, tokens.RefreshToken, refreshCookieMaxAge, secure)
}

// clearAuthCookies clears the cookies of a session.
func clearAuthCookies(w http.ResponseWriter, secure bool) {
	setAuthCookie(w, AccessTokenCookie, "", 0, secure)
	setAuthCookie(w, RefreshTokenCookie, "", 0, secure)
}

// setAuthCookie sets an auth cookie: HTTP only, so that scripts cannot read it; SameSite=Strict, so that browsers
// never send it with a request from another site; and Secure in production, so that it only travels over HTTPS.
func setAuthCookie(w http.ResponseWriter, name, value string, maxAge time.Duration, secure bool) {
	cookie := &http.Cookie{ //nolint:gosec // HttpOnly and SameSite always, Secure in production (HTTPS)
		Name:     name,
		Value:    value,
		Path:     cookiePath,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   secure,
		Expires:  time.Now().Add(maxAge),
		MaxAge:   int(maxAge / time.Second),
	}

	if maxAge == 0 {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0)
	}

	http.SetCookie(w, cookie)
}

// Passwords hashes and checks passwords with bcrypt.
type Passwords struct {
	dummy     []byte
	dummyOnce sync.Once
}

// Hash is the bcrypt hash of a new password, which must be at least minPasswordLength characters.
func (p *Passwords) Hash(password string) (string, error) {
	if len([]rune(password)) < minPasswordLength {
		return "", userInputError(MsgPasswordTooShort)
	}

	if len(password) > MaxPasswordBytes {
		// bcrypt reads 72 bytes at most: refused rather than cut short silently
		return "", userInputError(MsgPasswordTooLong)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)

	return string(hash), err
}

// Compare is whether a password is the one of a hash.
func (p *Passwords) Compare(password, hash string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// Dummy is a hash of a random password, to compare passwords against when there is no account, so that the
// comparison takes as long as for a real one.
func (p *Passwords) Dummy() string {
	p.dummyOnce.Do(func() {
		p.dummy, _ = bcrypt.GenerateFromPassword([]byte(rand.Text()), bcryptCost)
	})

	return string(p.dummy)
}

// RateLimit is how many requests a window allows.
type RateLimit struct {
	Limit  int
	Window time.Duration
}

// RateLimitName names a limit.
type RateLimitName string

// The limits of the auth endpoints, counted in Redis so that they hold across every gateway replica.
//
//   - login: every attempt per client IP, against password spraying. Failed attempts only, per account (the email as
//     typed, known or not) and client IP, against guessing one account's password; and per account from every IP, at
//     a higher limit, against guessing it from many IPs. Someone else's wrong passwords then lock the owner out only
//     after the higher limit. A successful login clears its account's counts.
//   - signup: per client IP, against mass account creation and probing for taken emails.
//   - refresh: per client IP.
//   - email and password changes: per account, together, since both check the current password: against guessing it
//     with a stolen access token. A successful change clears the count.
//   - forgot password: per client IP, and per account, so that nobody can flood an inbox with reset mails.
//   - reset password: per client IP.
//   - search: per client IP, since each search costs OpenSearch far more than a read of a record.
const (
	LoginPerIP                   RateLimitName = "loginPerIp"
	LoginFailuresPerAccountAndIP RateLimitName = "loginFailuresPerAccountAndIp"
	LoginFailuresPerAccount      RateLimitName = "loginFailuresPerAccount"
	SignupPerIP                  RateLimitName = "signupPerIp"
	RefreshPerIP                 RateLimitName = "refreshPerIp"
	PasswordCheckPerAccount      RateLimitName = "passwordCheckPerAccount"
	ForgotPasswordPerIP          RateLimitName = "forgotPasswordPerIp"
	ForgotPasswordPerAccount     RateLimitName = "forgotPasswordPerAccount"
	ResetPasswordPerIP           RateLimitName = "resetPasswordPerIp"
	SearchPerIP                  RateLimitName = "searchPerIp"
)

// RateLimits are the limits by name.
var RateLimits = map[RateLimitName]RateLimit{
	LoginPerIP:                   {50, 15 * time.Minute},
	LoginFailuresPerAccountAndIP: {10, 15 * time.Minute},
	LoginFailuresPerAccount:      {100, 15 * time.Minute},
	SignupPerIP:                  {10, 60 * time.Minute},
	RefreshPerIP:                 {120, 15 * time.Minute},
	PasswordCheckPerAccount:      {10, 15 * time.Minute},
	ForgotPasswordPerIP:          {10, 60 * time.Minute},
	ForgotPasswordPerAccount:     {3, 60 * time.Minute},
	ResetPasswordPerIP:           {20, 15 * time.Minute},
	SearchPerIP:                  {120, time.Minute},
}

// A fixed window: the first hit of a window starts its expiry. Returns the count and the time left in the window.
var hitScript = redis.NewScript(`
local count = redis.call('INCR', KEYS[1])
if count == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return { count, redis.call('PTTL', KEYS[1]) }
`)

// Counts a hit against every key (ARGV: the limit and window of each key, in turn), but only if none of them is used
// up yet: all or nothing, at once. Returns 0, or the time left in the window of a key that was used up.
var reserveScript = redis.NewScript(`
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') >= tonumber(ARGV[2 * i - 1]) then
    return math.max(1, redis.call('PTTL', KEYS[i]))
  end
end
for i = 1, #KEYS do
  if redis.call('INCR', KEYS[i]) == 1 then redis.call('PEXPIRE', KEYS[i], ARGV[2 * i]) end
end
return 0
`)

// Takes one hit back from every key that still counts one.
var releaseScript = redis.NewScript(`
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') > 0 then redis.call('DECR', KEYS[i]) end
end
return 0
`)

// Hit is a request counted against a limit, for a key (a client IP, an account).
type Hit struct {
	Name RateLimitName
	Key  string
}

// RateLimiter counts requests against the limits.
type RateLimiter struct {
	redis  redis.UniversalClient
	logger *slog.Logger
}

// AccountKey is a key for an account that does not keep the email itself in Redis or the logs. Emails differing only
// in case share it.
func AccountKey(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (l *RateLimiter) key(hit Hit) string {
	return redisKey(rateLimitKeyPrefix, string(hit.Name)+":"+hit.Key)
}

// Consume counts a request against each of the limits, and fails with 429 if any of them is exceeded.
func (l *RateLimiter) Consume(ctx context.Context, hits ...Hit) error {
	retryAfter := 0

	for _, hit := range hits {
		limit := RateLimits[hit.Name]

		result, err := hitScript.Run(ctx, l.redis, []string{l.key(hit)}, limit.Window.Milliseconds()).Int64Slice()
		if err != nil {
			return err
		}

		if result[0] <= int64(limit.Limit) {
			continue
		}

		// The key is a client address, a hashed email or an account id, which tells nothing more than the name
		l.logger.WarnContext(ctx, "Rate limit exceeded", slog.String("rateLimit", string(hit.Name)), slog.Int("limit", limit.Limit), slog.Int64("windowMs", limit.Window.Milliseconds()))

		retryAfter = max(retryAfter, seconds(result[1]))
	}

	if retryAfter > 0 {
		return tooManyRequests(retryAfter)
	}

	return nil
}

// Reserve counts a request against every limit, at once, unless one of them is already used up: then it counts
// nothing, and fails with 429. For limits that only count failures: the caller gives the reservation back with Reset
// once the request succeeds. Parallel requests cannot all pass a limit that none of them has counted against yet.
func (l *RateLimiter) Reserve(ctx context.Context, hits ...Hit) error {
	keys := make([]string, len(hits))
	args := make([]any, 0, 2*len(hits))

	for i, hit := range hits {
		keys[i] = l.key(hit)
		args = append(args, RateLimits[hit.Name].Limit, RateLimits[hit.Name].Window.Milliseconds())
	}

	ttl, err := reserveScript.Run(ctx, l.redis, keys, args...).Int64()
	if err != nil || ttl <= 0 {
		return err
	}

	names := make([]string, len(hits))
	for i, hit := range hits {
		names[i] = string(hit.Name)
	}

	l.logger.WarnContext(ctx, "Rate limit exceeded", slog.Any("rateLimits", names))

	return tooManyRequests(seconds(ttl))
}

// Release gives a reservation back, for a request that neither failed nor succeeded (a service error ended it).
func (l *RateLimiter) Release(ctx context.Context, hits ...Hit) error {
	keys := make([]string, len(hits))
	for i, hit := range hits {
		keys[i] = l.key(hit)
	}

	return releaseScript.Run(ctx, l.redis, keys).Err()
}

// Reset clears counts, such as an account's failed logins once it logs in.
func (l *RateLimiter) Reset(ctx context.Context, hits ...Hit) error {
	keys := make([]string, len(hits))
	for i, hit := range hits {
		keys[i] = l.key(hit)
	}

	return l.redis.Del(ctx, keys...).Err()
}

// seconds is a time left in milliseconds as whole seconds, at least 1.
func seconds(ms int64) int {
	return max(1, int(math.Ceil(float64(ms)/1000)))
}

// Uses up a token: if the account's reset key holds the token's hash, moves it to the account's pending key, with the
// time it had left, and says whether it did. A reset in progress keeps it there until it succeeds or fails.
var consumeScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('RENAME', KEYS[1], KEYS[2])
return 1
`)

// Puts a used token back, with its original deadline: only while it is still pending (not revoked or expired) and
// the account has had no new link since.
var restoreScript = redis.NewScript(`
if redis.call('GET', KEYS[2]) ~= ARGV[1] or redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('RENAME', KEYS[2], KEYS[1])
return 1
`)

// Forgets a used token once its reset has succeeded, unless another reset has used a newer one since.
var discardScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then redis.call('DEL', KEYS[1]) end
return 1
`)

// PasswordResets are the password reset tokens, in Redis so that every gateway replica knows them.
//
// A token is the account's id and 256 random bits, sent only in the mail: Redis keeps its SHA-256, so that a copy of
// Redis does not give working links. Each account has one key, which holds its one valid token: a new request
// replaces the previous link, and every change (create, use, revoke) is a single atomic command or script. A token
// being used moves to a pending key, so that a failed reset can put it back as it was, and a revoke meanwhile still
// revokes it. A token works once, for PasswordResetTTL.
type PasswordResets struct {
	redis redis.UniversalClient
	url   *url.URL
}

// resetClaim is a used token: its account, and its keys and hash to restore or discard it with.
type resetClaim struct {
	UserID string
	keys   []string
	hash   string
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (r *PasswordResets) keys(userID string) []string {
	return []string{redisKey(passwordResetKeyPrefix, userID), redisKey(passwordResetKeyPrefix+"-pending", userID)}
}

// Create creates the account's reset token, replacing any earlier one, and returns the link to send it in.
func (r *PasswordResets) Create(ctx context.Context, userID string) (string, error) {
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	token := userID + "." + base64.RawURLEncoding.EncodeToString(random)

	if err := r.redis.Set(ctx, r.keys(userID)[0], hashToken(token), PasswordResetTTL).Err(); err != nil {
		return "", err
	}

	link := *r.url
	query := link.Query()
	query.Set("token", token)
	link.RawQuery = query.Encode()

	return link.String(), nil
}

// Consume uses up a token, at once, so that two requests cannot both use it: it returns its claim, or nil if the
// token is unknown, expired, replaced or already used.
func (r *PasswordResets) Consume(ctx context.Context, token string) (*resetClaim, error) {
	separator := strings.LastIndex(token, ".")
	if separator <= 0 {
		return nil, nil
	}

	userID := token[:separator]
	claim := &resetClaim{UserID: userID, keys: r.keys(userID), hash: hashToken(token)}

	consumed, err := consumeScript.Run(ctx, r.redis, claim.keys, claim.hash).Int()
	if err != nil || consumed != 1 {
		return nil, err
	}

	return claim, nil
}

// Restore makes a used token work again, until its original deadline, unless it was revoked or the account has had
// a new link since: for a reset that failed before the password changed.
func (r *PasswordResets) Restore(ctx context.Context, claim *resetClaim) error {
	return restoreScript.Run(ctx, r.redis, claim.keys, claim.hash).Err()
}

// Discard forgets a used token for good, once the password has changed.
func (r *PasswordResets) Discard(ctx context.Context, claim *resetClaim) error {
	return discardScript.Run(ctx, r.redis, claim.keys[1:], claim.hash).Err()
}

// Revoke revokes the account's reset link, if it has one: after its password or email changes, an older link must
// not work.
func (r *PasswordResets) Revoke(ctx context.Context, userID string) error {
	return r.redis.Del(ctx, r.keys(userID)...).Err()
}
