// Copyright (c) 2026 Astrict. All Rights Reserved.
// See LICENSE.txt for license information.

package astrictauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// AuthServiceName is stored in Mattermost Users.AuthService for Astrict-managed accounts.
	AuthServiceName = "astrict"

	// SessionTokenPrefix marks synthetic Mattermost session tokens backed by Astrict Forward Auth.
	SessionTokenPrefix = "astrict:"

	// SessionPropUserID stores the Astrict user UUID on synthetic sessions.
	SessionPropUserID = "astrict_user_id"

	// SessionPropPermissions stores the serialized Astrict app.* permissions on synthetic sessions.
	SessionPropPermissions = "astrict_perms"

	// SessionPropCanInvite records whether the acting user can manage/invite Astrict project members.
	SessionPropCanInvite = "astrict_can_invite"

	// HeaderAuthType is injected by Astrict Forward Auth.
	HeaderAuthType = "X-Astrict-Auth-Type"

	// HeaderUserID is injected by Astrict Forward Auth for session requests.
	HeaderUserID = "X-Astrict-User-Id"

	// HeaderSessionID is injected by Astrict Forward Auth for session requests.
	HeaderSessionID = "X-Astrict-Session-Id"

	// HeaderUserAssertion is the signed acting-user assertion injected by Astrict Forward Auth.
	HeaderUserAssertion = "X-Astrict-User-Assertion"

	// HeaderActingUser is the header expected by Astrict's /workload/v1 endpoints for acting-user calls.
	HeaderActingUser = "X-Astrict-Acting-User"

	defaultCacheTTL     = 30 * time.Second
	defaultSyncInterval = 60 * time.Second
	defaultHTTPTimeout  = 10 * time.Second
)

var (
	// ErrNotFound indicates the user is not a member of the Astrict project.
	ErrNotFound = errors.New("astrict member not found")

	// ErrUnavailable indicates the Astrict workload API could not be reached or returned an error.
	ErrUnavailable = errors.New("astrict workload api unavailable")

	uuidPattern      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	invalidUserChars = regexp.MustCompile(`[^a-z0-9._-]+`)
	reservedNames    = map[string]bool{
		"all": true, "channel": true, "here": true, "matterbot": true, "system": true, "me": true, "admin": true,
	}
)

// Config configures the Astrict Forward Auth and Project Authorization integration.
type Config struct {
	Enabled                bool
	APIURL                 string
	WorkloadToken          string
	DefaultTeamName        string
	DefaultTeamDisplayName string
	CacheTTL               time.Duration
	SyncInterval           time.Duration
}

// ConfigFromEnv loads Astrict integration settings from standard Astrict runtime environment variables.
func ConfigFromEnv() Config {
	apiURL := strings.TrimRight(strings.TrimSpace(os.Getenv("ASTRICT_API_URL")), "/")
	token := strings.TrimSpace(os.Getenv("ASTRICT_WORKLOAD_TOKEN"))
	enabledEnv := strings.ToLower(strings.TrimSpace(os.Getenv("ASTRICT_AUTH_ENABLED")))

	enabled := apiURL != "" && token != ""
	if enabledEnv == "false" || enabledEnv == "0" || enabledEnv == "no" {
		enabled = false
	} else if enabledEnv == "true" || enabledEnv == "1" || enabledEnv == "yes" {
		enabled = true
	}

	teamName := strings.TrimSpace(os.Getenv("ASTRICT_DEFAULT_TEAM_NAME"))
	if teamName == "" {
		teamName = "workspace"
	}
	teamDisplayName := strings.TrimSpace(os.Getenv("ASTRICT_DEFAULT_TEAM_DISPLAY_NAME"))
	if teamDisplayName == "" {
		teamDisplayName = "Workspace"
	}

	cacheTTL := defaultCacheTTL
	if raw := strings.TrimSpace(os.Getenv("ASTRICT_CACHE_TTL_SECONDS")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			cacheTTL = time.Duration(secs) * time.Second
		}
	}

	syncInterval := defaultSyncInterval
	if raw := strings.TrimSpace(os.Getenv("ASTRICT_SYNC_INTERVAL_SECONDS")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs >= 5 {
			syncInterval = time.Duration(secs) * time.Second
		}
	}

	return Config{
		Enabled:                enabled,
		APIURL:                 apiURL,
		WorkloadToken:          token,
		DefaultTeamName:        teamName,
		DefaultTeamDisplayName: teamDisplayName,
		CacheTTL:               cacheTTL,
		SyncInterval:           syncInterval,
	}
}

// Member represents a project member returned by GET /workload/v1/members or /members/{user_id}.
type Member struct {
	UserID        string `json:"user_id"`
	Name          string `json:"name"`
	Email         string `json:"email"`
	AvatarInk     string `json:"avatar_ink"`
	AvatarSubject string `json:"avatar_subject"`
}

// MemberPage represents a paginated response from GET /workload/v1/members.
type MemberPage struct {
	Members    []Member `json:"members"`
	Total      int      `json:"total"`
	NextOffset *int     `json:"next_offset"`
}

// AccessGrant represents a permission grant returned by GET /workload/v1/users/{user_id}/access.
type AccessGrant struct {
	Permission  string     `json:"permission"`
	Source      string     `json:"source"`
	SourceLabel string     `json:"source_label"`
	ValidUntil  *time.Time `json:"valid_until"`
}

// MembershipCapabilities is returned by GET /workload/v1/membership-capabilities.
type MembershipCapabilities struct {
	CanManageProjectMembers      bool `json:"can_manage_project_members"`
	CanInviteOrganizationMembers bool `json:"can_invite_organization_members"`
}

// MembershipResult is returned by POST /workload/v1/members.
type MembershipResult struct {
	Result       string  `json:"result"`
	UserID       *string `json:"user_id"`
	Email        *string `json:"email"`
	InvitationID *string `json:"invitation_id"`
}

type cachedPerms struct {
	perms     map[string]bool
	expiresAt time.Time
}

// Client talks to Astrict's /workload/v1 API using the service's ASTRICT_WORKLOAD_TOKEN.
type Client struct {
	cfg        Config
	httpClient *http.Client

	mu    sync.RWMutex
	cache map[string]cachedPerms
}

// NewClient constructs a workload API client from Config.
func NewClient(cfg Config) *Client {
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = defaultCacheTTL
	}
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = defaultSyncInterval
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: defaultHTTPTimeout,
			Transport: &http.Transport{
				DisableKeepAlives: true,
			},
		},
		cache: make(map[string]cachedPerms),
	}
}

// Config returns the active Astrict configuration.
func (c *Client) Config() Config {
	return c.cfg
}

// Enabled reports whether Astrict Forward Auth integration is active.
func (c *Client) Enabled() bool {
	return c != nil && c.cfg.Enabled
}

// Configured reports whether the workload API URL and token are populated.
func (c *Client) Configured() bool {
	return c != nil && c.cfg.APIURL != "" && c.cfg.WorkloadToken != ""
}

// InvalidateUser removes a user's cached permissions.
func (c *Client) InvalidateUser(userID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.cache, userID)
	c.mu.Unlock()
}

// GetMember fetches a single active project member by Astrict user UUID.
func (c *Client) GetMember(ctx context.Context, userID string) (*Member, error) {
	if !c.Configured() {
		return nil, ErrUnavailable
	}
	if !IsValidUUID(userID) {
		return nil, ErrNotFound
	}
	endpoint := fmt.Sprintf("%s/members/%s", c.cfg.APIURL, url.PathEscape(userID))
	var member Member
	status, err := c.getJSON(ctx, endpoint, &member)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, status)
	}
	return &member, nil
}

// ListMembers returns all members of the Astrict project by paginating GET /members.
func (c *Client) ListMembers(ctx context.Context) ([]Member, error) {
	if !c.Configured() {
		return nil, ErrUnavailable
	}
	const limit = 100
	offset := 0
	var all []Member
	for {
		endpoint := fmt.Sprintf("%s/members?offset=%d&limit=%d", c.cfg.APIURL, offset, limit)
		var page MemberPage
		status, err := c.getJSON(ctx, endpoint, &page)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("%w: status %d", ErrUnavailable, status)
		}
		all = append(all, page.Members...)
		if page.NextOffset == nil || *page.NextOffset <= offset {
			break
		}
		offset = *page.NextOffset
	}
	return all, nil
}

// GetUserPermissions returns the user's effective app.* permissions in this environment (cached).
func (c *Client) GetUserPermissions(ctx context.Context, userID string) (map[string]bool, error) {
	if !c.Configured() {
		return nil, ErrUnavailable
	}
	if !IsValidUUID(userID) {
		return nil, ErrNotFound
	}

	now := time.Now()
	c.mu.RLock()
	entry, ok := c.cache[userID]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return clonePerms(entry.perms), nil
	}

	endpoint := fmt.Sprintf("%s/users/%s/access", c.cfg.APIURL, url.PathEscape(userID))
	var grants []AccessGrant
	status, err := c.getJSON(ctx, endpoint, &grants)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, status)
	}

	perms := make(map[string]bool, len(grants))
	for _, g := range grants {
		if g.ValidUntil != nil && !g.ValidUntil.After(now) {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(g.Permission))
		if key != "" {
			perms[key] = true
		}
	}

	c.mu.Lock()
	c.cache[userID] = cachedPerms{
		perms:     perms,
		expiresAt: now.Add(c.cfg.CacheTTL),
	}
	c.mu.Unlock()

	return clonePerms(perms), nil
}

// GetMembershipCapabilities queries GET /workload/v1/membership-capabilities for the acting user.
// Non-organization members or missing assertions safely return false capabilities without error.
func (c *Client) GetMembershipCapabilities(ctx context.Context, actingUserAssertion string) (*MembershipCapabilities, error) {
	if !c.Configured() {
		return nil, ErrUnavailable
	}
	actingUserAssertion = strings.TrimSpace(actingUserAssertion)
	if actingUserAssertion == "" {
		return &MembershipCapabilities{}, nil
	}

	endpoint := fmt.Sprintf("%s/membership-capabilities", c.cfg.APIURL)
	var caps MembershipCapabilities
	status, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, map[string]string{
		HeaderActingUser: actingUserAssertion,
	}, &caps)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return &MembershipCapabilities{}, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, status)
	}
	return &caps, nil
}

// AddOrInviteMemberByEmail calls POST /workload/v1/members on behalf of the acting user
// to add an existing org member to the project or send an Astrict project invitation email.
func (c *Client) AddOrInviteMemberByEmail(ctx context.Context, actingUserAssertion, email, idempotencyKey string) (*MembershipResult, int, string, error) {
	if !c.Configured() {
		return nil, http.StatusServiceUnavailable, "Astrict workload API is unavailable", ErrUnavailable
	}
	actingUserAssertion = strings.TrimSpace(actingUserAssertion)
	if actingUserAssertion == "" {
		return nil, http.StatusForbidden, "Missing Astrict acting user assertion", nil
	}
	payload, err := json.Marshal(map[string]string{
		"email": strings.ToLower(strings.TrimSpace(email)),
	})
	if err != nil {
		return nil, http.StatusBadRequest, "Invalid email", err
	}
	endpoint := fmt.Sprintf("%s/members", c.cfg.APIURL)
	var result MembershipResult
	var errBody string
	status, err := c.doJSONWithErrorBody(ctx, http.MethodPost, endpoint, payload, map[string]string{
		HeaderActingUser:  actingUserAssertion,
		"Idempotency-Key": idempotencyKey,
		"Content-Type":    "application/json",
	}, &result, &errBody)
	if err != nil {
		return nil, http.StatusServiceUnavailable, "Astrict invitation service unavailable", err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		msg := extractAstrictErrorMessage(errBody, status)
		return nil, status, msg, nil
	}
	return &result, status, "", nil
}

func extractAstrictErrorMessage(body string, status int) string {
	var parsed struct {
		Error  string `json:"error"`
		Detail any    `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err == nil {
		if s := strings.TrimSpace(parsed.Error); s != "" {
			return s
		}
		if s, ok := parsed.Detail.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return fmt.Sprintf("Astrict invitation failed (HTTP %d)", status)
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out any) (int, error) {
	return c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, out)
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, body []byte, extraHeaders map[string]string, out any) (int, error) {
	return c.doJSONWithErrorBody(ctx, method, endpoint, body, extraHeaders, out, nil)
}

func (c *Client) doJSONWithErrorBody(ctx context.Context, method, endpoint string, body []byte, extraHeaders map[string]string, out any, errBody *string) (int, error) {
	var resp *http.Response
	var err error
	for attempt := range 2 {
		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, reqErr := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
		if reqErr != nil {
			return 0, fmt.Errorf("%w: %v", ErrUnavailable, reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.WorkloadToken)
		req.Header.Set("Accept", "application/json")
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err = c.httpClient.Do(req)
		if err == nil {
			break
		}
		if attempt == 0 && ctx.Err() == nil {
			continue
		}
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if errBody != nil {
			*errBody = string(raw)
		}
		return resp.StatusCode, nil
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("%w: decode error: %v", ErrUnavailable, err)
		}
	}
	return resp.StatusCode, nil
}

func clonePerms(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// IsValidUUID reports whether s is a canonical hyphenated UUID string.
func IsValidUUID(s string) bool {
	return uuidPattern.MatchString(strings.TrimSpace(s))
}

// SplitName splits a display name into Mattermost FirstName and LastName fields.
func SplitName(fullName string) (string, string) {
	parts := strings.Fields(strings.TrimSpace(fullName))
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return parts[0], ""
	default:
		return parts[0], strings.Join(parts[1:], " ")
	}
}

// DeriveUsername derives a valid Mattermost username from an Astrict member's email (or name).
// If collisionSuffix is true, a short deterministic suffix from userID is appended.
func DeriveUsername(email, name, userID string, collisionSuffix bool) string {
	base := ""
	if at := strings.IndexByte(email, '@'); at > 0 {
		base = email[:at]
	} else {
		base = name
	}
	base = strings.ToLower(strings.TrimSpace(base))
	base = invalidUserChars.ReplaceAllString(base, ".")
	base = strings.Trim(base, "._-")
	for strings.Contains(base, "..") {
		base = strings.ReplaceAll(base, "..", ".")
	}
	if base == "" || !isASCIIAlphaNum(base[0]) {
		base = "user" + shortID(userID)
	}
	if reservedNames[base] {
		collisionSuffix = true
	}
	if collisionSuffix {
		suffix := "-" + shortID(userID)
		maxBase := 64 - len(suffix)
		if len(base) > maxBase {
			base = strings.TrimRight(base[:maxBase], "._-")
		}
		base += suffix
	}
	if len(base) > 64 {
		base = strings.TrimRight(base[:64], "._-")
	}
	return base
}

func shortID(userID string) string {
	clean := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(userID)), "-", "")
	if len(clean) >= 6 {
		return clean[:6]
	}
	if clean == "" {
		return "000000"
	}
	return clean
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}
