// Package entra implements directory.Directory against Microsoft Graph. It
// lists all users and application registrations in bulk, indexes every
// identifier each exposes (object id, UPN, mail, proxy/other addresses, app id),
// and serves lookups from an in-memory snapshot refreshed lazily on a TTL —
// so steady-state lookups cost nothing and Graph is hit at most once per
// refresh interval regardless of lookup volume.
package entra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"insights/pkg/directory"
)

// Microsoft public-cloud endpoints. Override via Config for sovereign clouds
// (e.g. graph.microsoft.us) or for tests.
const (
	defaultGraphBase = "https://graph.microsoft.com/v1.0"
	defaultLoginBase = "https://login.microsoftonline.com"

	// graphScope is the client-credentials scope: ".default" requests the
	// application permissions already consented for the app registration
	// (here User.Read.All and Application.Read.All).
	graphScope = "https://graph.microsoft.com/.default"
)

const (
	defaultRefreshInterval = 6 * time.Hour    // how long a snapshot is served before a refresh
	refreshTimeout         = 5 * time.Minute  // budget for a full users+apps refresh incl. throttling backoff
	minRefreshGap          = time.Minute      // floor between refresh attempts (throttles retries)
	httpTimeout            = 30 * time.Second // per-request (single page) ceiling
	pageSize               = 999              // Graph's maximum $top for directory objects

	maxRetries     = 5                      // per-request retries on throttling / transient errors
	maxPages       = 5000                   // backstop against a looping @odata.nextLink (~5M objects)
	retryBaseDelay = 500 * time.Millisecond // first backoff step; doubles each retry
	retryMaxDelay  = 30 * time.Second       // cap on our own exponential backoff
)

// Environment variables read by FromEnv.
const (
	envTenantID            = "INSIGHTS_ENTRA_TENANT_ID"
	envClientID            = "INSIGHTS_ENTRA_CLIENT_ID"
	envClientSecret        = "INSIGHTS_ENTRA_CLIENT_SECRET"
	envUsernameStripPrefix = "INSIGHTS_ENTRA_USERNAME_STRIP_PREFIX"
)

// Config configures an Entra-backed directory. TenantID, ClientID and
// ClientSecret are required; the rest have sane defaults.
type Config struct {
	TenantID     string
	ClientID     string
	ClientSecret string

	// RefreshInterval is how long a loaded snapshot is served before the next
	// Lookup triggers a background refresh. Zero uses defaultRefreshInterval.
	RefreshInterval time.Duration

	// HTTPClient is used for all token and Graph requests. Zero uses a client
	// with a 30s timeout.
	HTTPClient *http.Client

	// GraphBaseURL and LoginBaseURL override the Microsoft endpoints. Zero uses
	// the public-cloud defaults.
	GraphBaseURL string
	LoginBaseURL string

	// UsernameStripPrefix is an optional regexp matched against the derived
	// username (the UPN's local part, lower-cased) and removed wherever it
	// matches — e.g. "^[uec]" turns "uivz" into "ivz". Empty disables stripping.
	UsernameStripPrefix string

	// Logf records background refresh failures. Zero uses log.Printf.
	Logf func(format string, args ...any)
}

// snapshot is an immutable index built from one full directory load. It is
// published via atomic.Pointer and never mutated after publication, so readers
// need no lock.
type snapshot struct {
	byKey    map[string]directory.Identity // NormalizeKey(alias) -> identity
	loadedAt time.Time
}

// Directory is the Microsoft Graph-backed directory.Directory implementation.
type Directory struct {
	cfg  Config
	http *http.Client

	// usernameStrip is the compiled Config.UsernameStripPrefix, or nil when unset.
	usernameStrip *regexp.Regexp

	snap atomic.Pointer[snapshot]

	// access token cache, valid until tokExpiry.
	tokMu     sync.Mutex
	token     string
	tokExpiry time.Time

	// refresh single-flight + retry throttle.
	refMu       sync.Mutex
	refreshing  bool
	lastAttempt time.Time

	// crawlMu serializes Refresh so concurrent callers share one Graph crawl.
	crawlMu sync.Mutex
}

var (
	_ directory.Directory = (*Directory)(nil)
	_ directory.Lister    = (*Directory)(nil)
)

// New validates cfg and returns a directory. It performs no I/O: the first
// directory load happens lazily on the first Lookup (or eagerly if you call
// Refresh). It errors when required credentials are missing or
// UsernameStripPrefix is not a valid regexp.
func New(cfg Config) (*Directory, error) {
	if cfg.TenantID == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("entra: TenantID, ClientID and ClientSecret are required")
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = defaultRefreshInterval
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: httpTimeout}
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	d := &Directory{cfg: cfg, http: cfg.HTTPClient}
	if cfg.UsernameStripPrefix != "" {
		re, err := regexp.Compile(cfg.UsernameStripPrefix)
		if err != nil {
			return nil, fmt.Errorf("entra: invalid UsernameStripPrefix: %w", err)
		}
		d.usernameStrip = re
	}
	return d, nil
}

// FromEnv builds an Entra directory from INSIGHTS_ENTRA_TENANT_ID / _CLIENT_ID /
// _CLIENT_SECRET (and the optional INSIGHTS_ENTRA_USERNAME_STRIP_PREFIX). ok is
// false when any credential is unset, so the caller can fall back to no
// resolution.
func FromEnv() (d *Directory, ok bool) {
	d, err := New(Config{
		TenantID:            os.Getenv(envTenantID),
		ClientID:            os.Getenv(envClientID),
		ClientSecret:        os.Getenv(envClientSecret),
		UsernameStripPrefix: os.Getenv(envUsernameStripPrefix),
	})
	if err != nil {
		return nil, false
	}
	return d, true
}

// Lookup resolves an identifier from the current snapshot. If no snapshot has
// loaded yet, or the loaded one is older than RefreshInterval, it kicks off a
// background refresh and serves whatever it currently has (a miss on cold
// start, the stale snapshot otherwise) without blocking.
func (d *Directory) Lookup(id string) (directory.Identity, bool) {
	s := d.snap.Load()
	if d.Stale() {
		d.maybeRefresh()
	}
	if s == nil {
		return directory.Identity{}, false
	}
	idt, ok := s.byKey[directory.NormalizeKey(id)]
	return idt, ok
}

// Stale reports whether no snapshot is loaded or it is older than RefreshInterval.
func (d *Directory) Stale() bool {
	s := d.snap.Load()
	return s == nil || time.Since(s.loadedAt) >= d.cfg.RefreshInterval
}

// LoadedAt returns when the current snapshot was loaded; zero if none has.
func (d *Directory) LoadedAt() time.Time {
	if s := d.snap.Load(); s != nil {
		return s.loadedAt
	}
	return time.Time{}
}

// Seed publishes previously persisted records as the snapshot, stamped
// loadedAt, so a restart serves the last known directory instead of waiting on
// a full Graph crawl. It is a no-op once a snapshot has loaded.
func (d *Directory) Seed(records []directory.Record, loadedAt time.Time) {
	if len(records) == 0 {
		return
	}
	byKey := make(map[string]directory.Identity, len(records))
	for _, r := range records {
		put(byKey, r.Alias, directory.Identity{
			ID:         r.ID,
			Name:       r.Name,
			Kind:       r.Kind,
			Department: r.Department,
			Location:   r.Location,
			Username:   r.Username,
		}, true)
	}
	d.snap.CompareAndSwap(nil, &snapshot{byKey: byKey, loadedAt: loadedAt})
}

// maybeRefresh starts a background refresh unless one is already running or the
// previous attempt was too recent (throttling retries during an outage).
func (d *Directory) maybeRefresh() {
	d.refMu.Lock()
	if d.refreshing || time.Since(d.lastAttempt) < minRefreshGap {
		d.refMu.Unlock()
		return
	}
	d.refreshing = true
	d.lastAttempt = time.Now()
	d.refMu.Unlock()

	go func() {
		defer func() {
			d.refMu.Lock()
			d.refreshing = false
			d.refMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		defer cancel()
		if err := d.Refresh(ctx); err != nil {
			d.cfg.Logf("directory: entra refresh failed: %v", err)
		}
	}()
}

// Refresh performs a full directory load and atomically publishes a new
// snapshot. It is safe to call directly to warm the cache at startup; lookups
// otherwise drive it automatically. A call that waited on a concurrent crawl
// reuses its result instead of crawling again.
func (d *Directory) Refresh(ctx context.Context) error {
	start := time.Now()
	d.crawlMu.Lock()
	defer d.crawlMu.Unlock()
	if s := d.snap.Load(); s != nil && s.loadedAt.After(start) {
		return nil
	}

	tok, err := d.accessToken(ctx)
	if err != nil {
		return fmt.Errorf("acquire token: %w", err)
	}

	// Users and service principals are independent collections; crawl both at once.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	byKey := make(map[string]directory.Identity)
	spKeys := make(map[string]directory.Identity)
	var userErr, spErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		if userErr = d.loadUsers(ctx, tok, byKey); userErr != nil {
			cancel()
		}
	})
	wg.Go(func() {
		if spErr = d.loadServicePrincipals(ctx, tok, spKeys); spErr != nil {
			cancel()
		}
	})
	wg.Wait()
	if userErr != nil {
		return fmt.Errorf("list users: %w", userErr)
	}
	if spErr != nil {
		return fmt.Errorf("list service principals: %w", spErr)
	}
	// Service principal keys are primary and overwrite, as when loaded after users.
	for k, v := range spKeys {
		byKey[k] = v
	}
	d.snap.Store(&snapshot{byKey: byKey, loadedAt: time.Now()})
	return nil
}

// Records yields one directory.Record per known alias, for directory.Export to
// serialize. It yields nothing when no snapshot has loaded yet.
func (d *Directory) Records() iter.Seq[directory.Record] {
	return func(yield func(directory.Record) bool) {
		s := d.snap.Load()
		if s == nil {
			return
		}
		for alias, idt := range s.byKey {
			if !yield(directory.Record{
				Alias:      alias,
				ID:         idt.ID,
				Name:       idt.Name,
				Kind:       idt.Kind,
				Department: idt.Department,
				Location:   idt.Location,
				Username:   idt.Username,
			}) {
				return
			}
		}
	}
}

// accessToken returns a cached client-credentials token, fetching a fresh one
// when none is cached or the current one is near expiry.
func (d *Directory) accessToken(ctx context.Context) (string, error) {
	d.tokMu.Lock()
	defer d.tokMu.Unlock()
	if d.token != "" && time.Now().Before(d.tokExpiry) {
		return d.token, nil
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {d.cfg.ClientID},
		"client_secret": {d.cfg.ClientSecret},
		"scope":         {graphScope},
	}
	endpoint := d.loginBase() + "/" + d.cfg.TenantID + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := d.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var tr struct {
		AccessToken      string `json:"access_token"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", fmt.Errorf("decode token response (%s): %w", resp.Status, err)
	}
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		if tr.Error != "" {
			return "", fmt.Errorf("token endpoint: %s: %s", tr.Error, tr.ErrorDescription)
		}
		return "", fmt.Errorf("token endpoint: %s", resp.Status)
	}

	d.token = tr.AccessToken
	// Renew a minute early to avoid races against the hard expiry.
	d.tokExpiry = time.Now().Add(time.Duration(tr.ExpiresIn)*time.Second - time.Minute)
	return d.token, nil
}

// graphUser mirrors the $select-ed fields of a Graph user object. The address
// and username fields are indexed as lookup keys so an incoming user.id can be
// an object id, an email (UPN / mail / alias), or a bare username (the cloud
// mailNickname or the on-prem sAMAccountName) and still resolve to one identity.
type graphUser struct {
	ID                       string   `json:"id"`
	DisplayName              string   `json:"displayName"`
	UserPrincipalName        string   `json:"userPrincipalName"`
	Mail                     string   `json:"mail"`
	MailNickname             string   `json:"mailNickname"`
	OnPremisesSamAccountName string   `json:"onPremisesSamAccountName"`
	OtherMails               []string `json:"otherMails"`
	ProxyAddresses           []string `json:"proxyAddresses"`
	// Department and OfficeLocation mirror the Teams contact-card fields; both
	// are plain user attributes covered by the User.Read.All permission already
	// in use.
	Department     string `json:"department"`
	OfficeLocation string `json:"officeLocation"`
}

// usernameFromUPN reduces a UPN to a short username: the local part before
// '@', lower-cased, with the configured UsernameStripPrefix regexp (if any)
// removed wherever it matches. UPNs that aren't email-shaped pass the
// local-part step through unchanged.
func (d *Directory) usernameFromUPN(upn string) string {
	u := upn
	if i := strings.IndexByte(u, '@'); i >= 0 {
		u = u[:i]
	}
	u = strings.ToLower(u)
	if d.usernameStrip != nil {
		u = d.usernameStrip.ReplaceAllString(u, "")
	}
	return u
}

func (d *Directory) loadUsers(ctx context.Context, tok string, dst map[string]directory.Identity) error {
	first := d.graphBase() + "/users?$select=id,displayName,userPrincipalName,mail,mailNickname,onPremisesSamAccountName,otherMails,proxyAddresses,department,officeLocation&$top=" + strconv.Itoa(pageSize)
	return fetchPaged(ctx, d, tok, first, func(users []graphUser) {
		for _, u := range users {
			idt := directory.Identity{
				ID:         u.ID,
				Name:       u.DisplayName,
				Kind:       directory.KindUser,
				Department: u.Department,
				Location:   u.OfficeLocation,
				Username:   d.usernameFromUPN(u.UserPrincipalName),
			}
			// Primary identifiers are authoritative and overwrite; secondary
			// aliases (extra emails, usernames) only fill gaps so they can't
			// shadow a primary key.
			put(dst, u.ID, idt, true)
			put(dst, u.UserPrincipalName, idt, true)
			put(dst, u.Mail, idt, true)
			put(dst, u.MailNickname, idt, false)
			put(dst, u.OnPremisesSamAccountName, idt, false)
			for _, m := range u.OtherMails {
				put(dst, m, idt, false)
			}
			for _, p := range u.ProxyAddresses {
				// proxyAddresses also holds non-SMTP entries (X500:, SIP:, …) that
				// never appear in telemetry; indexing them only bloats the table and
				// invites alias collisions, so keep SMTP addresses only.
				if addr, ok := smtpAddress(p); ok {
					put(dst, addr, idt, false)
				}
			}
		}
	})
}

// graphServicePrincipal mirrors the $select-ed fields of a Graph service
// principal — the runtime identity of an application in the tenant.
type graphServicePrincipal struct {
	ID          string `json:"id"`    // service principal object id (a token's "oid")
	AppID       string `json:"appId"` // client id, the stable public identifier
	DisplayName string `json:"displayName"`
}

// loadServicePrincipals indexes service principals, the runtime identity an
// application presents when calling: a client-credentials token carries the SP
// object id as "oid" and the appId as "appid". It is the sole source for apps —
// /applications is intentionally not loaded, because an app registration's own
// object id never appears in a token, and a registration with no service
// principal can't authenticate (so it never appears in telemetry). SPs also
// cover enterprise apps and managed identities that have no app registration.
func (d *Directory) loadServicePrincipals(ctx context.Context, tok string, dst map[string]directory.Identity) error {
	first := d.graphBase() + "/servicePrincipals?$select=id,appId,displayName&$top=" + strconv.Itoa(pageSize)
	return fetchPaged(ctx, d, tok, first, func(sps []graphServicePrincipal) {
		for _, sp := range sps {
			id := sp.AppID // the stable, cross-tenant app identifier
			if id == "" {
				id = sp.ID
			}
			idt := directory.Identity{
				ID:   id,
				Name: sp.DisplayName,
				Kind: directory.KindApplication,
			}
			// Resolve an app whether telemetry carries the SP object id or the
			// appId; both collapse to one identity keyed by appId.
			put(dst, sp.ID, idt, true)
			put(dst, sp.AppID, idt, true)
		}
	})
}

// fetchPaged walks a Graph collection from first, following @odata.nextLink
// until exhausted, and hands each page's items to consume. It is generic over
// the element type so users and applications share one correct paging loop.
// nextLink values are absolute and used verbatim, as Graph requires. maxPages
// backstops a malformed self-referential link.
func fetchPaged[T any](ctx context.Context, d *Directory, tok, first string, consume func([]T)) error {
	for next, pages := first, 0; next != ""; pages++ {
		if pages >= maxPages {
			return fmt.Errorf("paging exceeded %d pages", maxPages)
		}
		var page struct {
			Value    []T    `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := d.getJSON(ctx, tok, next, &page); err != nil {
			return err
		}
		consume(page.Value)
		next = page.NextLink
	}
	return nil
}

// getJSON performs an authenticated Graph GET and decodes the JSON body,
// retrying transient failures — HTTP 429 (throttling) and 5xx, plus transport
// errors — up to maxRetries with backoff that honours Retry-After. Other
// non-200 responses (e.g. 401/403) are returned immediately. The caller passes
// absolute URLs, including @odata.nextLink values, verbatim.
func (d *Directory) getJSON(ctx context.Context, tok, rawURL string, out any) error {
	var lastErr error
	for attempt := 0; ; attempt++ {
		suggested, retryable, err := d.tryGet(ctx, tok, rawURL, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable || attempt >= maxRetries {
			return lastErr
		}
		// Honour the server's Retry-After when given; otherwise back off
		// exponentially. ctx bounds the total wait.
		delay := suggested
		if delay <= 0 {
			delay = backoff(attempt)
		}
		if werr := sleepCtx(ctx, delay); werr != nil {
			return werr
		}
	}
}

// tryGet performs one Graph GET attempt. On 200 it decodes into out and returns
// a nil error. Otherwise it reports whether the failure is transient (worth
// retrying) and, for throttling, the server-suggested wait.
func (d *Directory) tryGet(ctx context.Context, tok, rawURL string, out any) (suggested time.Duration, retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")

	resp, err := d.http.Do(req)
	if err != nil {
		return 0, true, err // transport error — transient
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		return 0, false, json.NewDecoder(resp.Body).Decode(out)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<10))
		return retryAfter(resp.Header), true, fmt.Errorf("GET %s: %s: %s", rawURL, resp.Status, strings.TrimSpace(string(body)))
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<10))
		return 0, false, fmt.Errorf("GET %s: %s: %s", rawURL, resp.Status, strings.TrimSpace(string(body)))
	}
}

// retryAfter parses a Retry-After header in delta-seconds form (what Graph
// sends), returning 0 when absent or unparseable so the caller falls back to
// exponential backoff. ctx — not a clamp here — bounds an over-large value.
func retryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// backoff returns an exponential delay for a zero-based retry attempt
// (500ms, 1s, 2s, …), capped at retryMaxDelay.
func backoff(attempt int) time.Duration {
	delay := retryBaseDelay << attempt
	if delay <= 0 || delay > retryMaxDelay { // <=0 guards the shift overflowing
		return retryMaxDelay
	}
	return delay
}

// sleepCtx waits for delay or until ctx is done, whichever comes first.
func sleepCtx(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (d *Directory) graphBase() string {
	if d.cfg.GraphBaseURL != "" {
		return strings.TrimRight(d.cfg.GraphBaseURL, "/")
	}
	return defaultGraphBase
}

func (d *Directory) loginBase() string {
	if d.cfg.LoginBaseURL != "" {
		return strings.TrimRight(d.cfg.LoginBaseURL, "/")
	}
	return defaultLoginBase
}

// put indexes id under NormalizeKey(key). A non-empty key is skipped when it
// already holds a value and force is false, so authoritative (primary) keys win
// over secondary aliases regardless of load order.
func put(dst map[string]directory.Identity, key string, id directory.Identity, force bool) {
	k := directory.NormalizeKey(key)
	if k == "" {
		return
	}
	if _, exists := dst[k]; exists && !force {
		return
	}
	dst[k] = id
}

// smtpAddress returns the bare address of an SMTP proxy address (case-insensitive
// "smtp:" scheme), and false for any other scheme (X500:, SIP:, …) or a value
// with no scheme.
func smtpAddress(p string) (string, bool) {
	const scheme = "smtp:"
	if len(p) >= len(scheme) && strings.EqualFold(p[:len(scheme)], scheme) {
		return p[len(scheme):], true
	}
	return "", false
}
