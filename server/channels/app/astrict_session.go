// Copyright (c) 2026 Astrict. All Rights Reserved.
// See LICENSE.txt for license information.

package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/shared/mlog"
	"github.com/mattermost/mattermost/server/public/shared/request"
	"github.com/mattermost/mattermost/server/v8/channels/app/astrictauth"
	"github.com/mattermost/mattermost/server/v8/channels/store"
)

const (
	astrictSessionRefreshMillis = 60 * 1000
	astrictSessionCacheTTL      = 30 * time.Second
)

type cachedAstrictSession struct {
	session         *model.Session
	hasCapabilities bool
	expiresAt       time.Time
}

var (
	astrictProvisionMu    sync.Mutex
	astrictSessionCacheMu sync.RWMutex
	astrictSessionCache   = make(map[string]cachedAstrictSession)
	astrictUserLocksMu    sync.Mutex
	astrictUserLocks      = make(map[string]*sync.Mutex)
	astrictOnDemandSyncMu sync.Mutex
	astrictLastSyncAt     time.Time
)

func astrictUserLock(astrictUserID string) *sync.Mutex {
	astrictUserLocksMu.Lock()
	defer astrictUserLocksMu.Unlock()
	mu, ok := astrictUserLocks[astrictUserID]
	if !ok {
		mu = &sync.Mutex{}
		astrictUserLocks[astrictUserID] = mu
	}
	return mu
}

func invalidateAstrictSessionCache(astrictUserID string) {
	astrictSessionCacheMu.Lock()
	delete(astrictSessionCache, astrictUserID)
	astrictSessionCacheMu.Unlock()
}

func cloneAstrictSession(src *model.Session, astrictSessionID string) *model.Session {
	cp := src.DeepCopy()
	if sid := strings.TrimSpace(astrictSessionID); sid != "" {
		cp.Id = sid
	}
	return cp
}

// AstrictAuthClient returns the server's Astrict workload API client (lazy-initialized from env).
func (s *Server) AstrictAuthClient() *astrictauth.Client {
	if s.astrictAuth == nil {
		s.astrictAuth = astrictauth.NewClient(astrictauth.ConfigFromEnv())
	}
	return s.astrictAuth
}

// AstrictAuthEnabled reports whether Astrict Forward Auth and Project Authorization are active.
func (s *Server) AstrictAuthEnabled() bool {
	return s.AstrictAuthClient().Enabled()
}

// AstrictAuthEnabled reports whether Astrict Forward Auth and Project Authorization are active.
func (a *App) AstrictAuthEnabled() bool {
	return a.Srv().AstrictAuthEnabled()
}

// AstrictSessionFromUserID resolves (and JIT-provisions) a synthetic Mattermost session for an
// Astrict-authenticated user UUID. When verifyMembership is true (e.g. during periodic WebSocket
// session re-validation), it also verifies the user is still an active member of the Astrict project.
func (a *App) AstrictSessionFromUserID(
	rctx request.CTX,
	astrictUserID string,
	astrictSessionID string,
	actingUserAssertion string,
	verifyMembership bool,
) (*model.Session, *model.AppError) {
	client := a.Srv().AstrictAuthClient()
	if !client.Enabled() || !client.Configured() {
		return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "Astrict workload API is not configured", http.StatusServiceUnavailable)
	}
	astrictUserID = strings.TrimSpace(astrictUserID)
	if !astrictauth.IsValidUUID(astrictUserID) {
		return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "invalid Astrict user id", http.StatusUnauthorized)
	}

	hasAssertion := strings.TrimSpace(actingUserAssertion) != ""

	// Fast path: reuse recently resolved session for normal HTTP requests so parallel
	// browser page-load calls do not stampede Postgres and the Astrict workload API.
	// Never serve a capability-less (WebSocket) cache entry to an HTTP request that
	// carries an acting-user assertion.
	if !verifyMembership {
		astrictSessionCacheMu.RLock()
		entry, ok := astrictSessionCache[astrictUserID]
		astrictSessionCacheMu.RUnlock()
		if ok && time.Now().Before(entry.expiresAt) && (!hasAssertion || entry.hasCapabilities) {
			return cloneAstrictSession(entry.session, astrictSessionID), nil
		}
	}

	// Coalesce concurrent cache-miss resolutions for the same user.
	userMu := astrictUserLock(astrictUserID)
	userMu.Lock()
	defer userMu.Unlock()

	if !verifyMembership {
		astrictSessionCacheMu.RLock()
		entry, ok := astrictSessionCache[astrictUserID]
		astrictSessionCacheMu.RUnlock()
		if ok && time.Now().Before(entry.expiresAt) && (!hasAssertion || entry.hasCapabilities) {
			return cloneAstrictSession(entry.session, astrictSessionID), nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var member *astrictauth.Member
	if verifyMembership {
		var err error
		member, err = client.GetMember(ctx, astrictUserID)
		if errors.Is(err, astrictauth.ErrNotFound) {
			client.InvalidateUser(astrictUserID)
			invalidateAstrictSessionCache(astrictUserID)
			if existing, nErr := a.Srv().Store().User().GetByAuth(&astrictUserID, astrictauth.AuthServiceName); nErr == nil && existing != nil && existing.DeleteAt == 0 {
				_, _ = a.UpdateActive(rctx, existing, false)
			}
			return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "user is no longer a project member", http.StatusUnauthorized)
		}
		if err != nil {
			a.Log().Warn("Failed to verify Astrict member", mlog.String("astrict_user_id", astrictUserID), mlog.Err(err))
			return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "Astrict authorization unavailable", http.StatusServiceUnavailable)
		}
	}

	user, nErr := a.Srv().Store().User().GetByAuth(&astrictUserID, astrictauth.AuthServiceName)
	var nfErr *store.ErrNotFound
	if nErr != nil && !errors.As(nErr, &nfErr) {
		a.Log().Warn("Failed to look up Astrict user in store", mlog.String("astrict_user_id", astrictUserID), mlog.Err(nErr))
		return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "database temporarily unavailable", http.StatusServiceUnavailable)
	}
	if nErr != nil || user == nil {
		if member == nil {
			var err error
			member, err = client.GetMember(ctx, astrictUserID)
			if errors.Is(err, astrictauth.ErrNotFound) {
				return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "user is not a project member", http.StatusForbidden)
			}
			if err != nil {
				a.Log().Warn("Failed to fetch Astrict member for JIT provisioning", mlog.String("astrict_user_id", astrictUserID), mlog.Err(err))
				return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "Astrict directory unavailable", http.StatusServiceUnavailable)
			}
		}
		var appErr *model.AppError
		user, appErr = a.upsertAstrictUser(rctx, member)
		if appErr != nil {
			return nil, appErr
		}
	} else if user.DeleteAt > 0 {
		if updated, appErr := a.UpdateActive(rctx, user, true); appErr == nil && updated != nil {
			user = updated
		}
	}

	perms, err := client.GetUserPermissions(ctx, astrictUserID)
	if err != nil {
		a.Log().Warn("Failed to fetch Astrict permissions", mlog.String("astrict_user_id", astrictUserID), mlog.Err(err))
		return nil, model.NewAppError("AstrictSessionFromUserID", "api.context.session_expired.app_error", nil, "Astrict authorization unavailable", http.StatusServiceUnavailable)
	}

	desiredRoles := astrictauth.MattermostRoles(perms)
	if user.Roles != desiredRoles {
		if updated, appErr := a.UpdateUserRoles(rctx, user.Id, desiredRoles, false); appErr == nil && updated != nil {
			user = updated
		} else if appErr != nil {
			a.Log().Warn("Failed to sync Mattermost user roles from Astrict", mlog.String("user_id", user.Id), mlog.Err(appErr))
		}
	}

	teamMembers, appErr := a.GetTeamMembersForUser(rctx, user.Id, "", false)
	if appErr != nil {
		teamMembers = nil
	}
	if len(teamMembers) == 0 {
		if team, tErr := a.ensureAstrictDefaultTeam(rctx, user.Id); tErr == nil && team != nil {
			if _, tm, addErr := a.AddUserToTeam(rctx, team.Id, user.Id, ""); addErr == nil && tm != nil {
				teamMembers = []*model.TeamMember{tm}
			}
		}
	}

	canInvite := "false"
	resolvedCaps := false
	if hasAssertion {
		caps, capErr := client.GetMembershipCapabilities(ctx, actingUserAssertion)
		if capErr != nil {
			a.Log().Warn("Failed to fetch Astrict membership capabilities", mlog.String("astrict_user_id", astrictUserID), mlog.Err(capErr))
		} else if caps != nil {
			resolvedCaps = true
			if caps.CanManageProjectMembers {
				canInvite = "true"
			}
		}
	} else {
		// Preserve previously resolved invite capability during WebSocket re-validation.
		astrictSessionCacheMu.RLock()
		if prev, ok := astrictSessionCache[astrictUserID]; ok && prev.session != nil && prev.session.Props != nil {
			if prevVal := prev.session.Props[astrictauth.SessionPropCanInvite]; prevVal != "" {
				canInvite = prevVal
			}
		}
		astrictSessionCacheMu.RUnlock()
	}

	now := model.GetMillis()
	sessionID := strings.TrimSpace(astrictSessionID)
	if sessionID == "" {
		sessionID = "astrict-" + astrictUserID
	}

	session := &model.Session{
		Id:             sessionID,
		Token:          astrictauth.SessionTokenPrefix + astrictUserID,
		CreateAt:       now,
		ExpiresAt:      now + astrictSessionRefreshMillis,
		LastActivityAt: now,
		UserId:         user.Id,
		Roles:          desiredRoles,
		IsOAuth:        false,
		TeamMembers:    teamMembers,
		Props: model.StringMap{
			astrictauth.SessionPropUserID:      astrictUserID,
			astrictauth.SessionPropPermissions: astrictauth.SerializePermissions(perms),
			astrictauth.SessionPropCanInvite:   canInvite,
		},
	}

	astrictSessionCacheMu.Lock()
	astrictSessionCache[astrictUserID] = cachedAstrictSession{
		session:         session.DeepCopy(),
		hasCapabilities: resolvedCaps,
		expiresAt:       time.Now().Add(astrictSessionCacheTTL),
	}
	astrictSessionCacheMu.Unlock()

	return session, nil
}

func (a *App) ensureAstrictDefaultTeam(rctx request.CTX, creatorUserID string) (*model.Team, *model.AppError) {
	cfg := a.Srv().AstrictAuthClient().Config()
	team, appErr := a.GetTeamByName(cfg.DefaultTeamName)
	if appErr == nil && team != nil && team.DeleteAt == 0 {
		return team, nil
	}

	team = &model.Team{
		Name:            cfg.DefaultTeamName,
		DisplayName:     cfg.DefaultTeamDisplayName,
		Type:            model.TeamOpen,
		AllowOpenInvite: true,
	}
	created, createErr := a.CreateTeam(rctx, team)
	if createErr != nil {
		// Handle race if another request created the team concurrently.
		if existing, getErr := a.GetTeamByName(cfg.DefaultTeamName); getErr == nil && existing != nil {
			return existing, nil
		}
		return nil, createErr
	}
	if creatorUserID != "" {
		_, _, _ = a.AddUserToTeam(rctx, created.Id, creatorUserID, "")
	}
	return created, nil
}

func (a *App) upsertAstrictUser(rctx request.CTX, member *astrictauth.Member) (*model.User, *model.AppError) {
	astrictProvisionMu.Lock()
	defer astrictProvisionMu.Unlock()

	authData := strings.TrimSpace(member.UserID)
	firstName, lastName := astrictauth.SplitName(member.Name)
	email := strings.ToLower(strings.TrimSpace(member.Email))
	if email == "" {
		return nil, model.NewAppError("upsertAstrictUser", "app.user.create_user.app_error", nil, "Astrict member is missing email", http.StatusBadGateway)
	}

	existing, err := a.Srv().Store().User().GetByAuth(&authData, astrictauth.AuthServiceName)
	if err == nil && existing != nil {
		changed := false
		if existing.Email != email {
			existing.Email = email
			changed = true
		}
		if existing.FirstName != firstName {
			existing.FirstName = firstName
			changed = true
		}
		if existing.LastName != lastName {
			existing.LastName = lastName
			changed = true
		}
		if changed {
			if updated, uErr := a.Srv().Store().User().Update(rctx, existing, true); uErr == nil && updated != nil {
				existing = updated.New
			}
		}
		if existing.DeleteAt > 0 {
			if reactivated, rErr := a.UpdateActive(rctx, existing, true); rErr == nil && reactivated != nil {
				existing = reactivated
			}
		}
		return existing, nil
	}

	// If a local user already exists with this email, bind them to Astrict.
	if byEmail, eErr := a.Srv().Store().User().GetByEmail(email); eErr == nil && byEmail != nil {
		byEmail.AuthService = astrictauth.AuthServiceName
		byEmail.AuthData = &authData
		byEmail.FirstName = firstName
		byEmail.LastName = lastName
		byEmail.EmailVerified = true
		if updated, uErr := a.Srv().Store().User().Update(rctx, byEmail, true); uErr == nil && updated != nil {
			byEmail = updated.New
		}
		if byEmail.DeleteAt > 0 {
			if reactivated, rErr := a.UpdateActive(rctx, byEmail, true); rErr == nil && reactivated != nil {
				byEmail = reactivated
			}
		}
		return byEmail, nil
	}

	username := astrictauth.DeriveUsername(email, member.Name, authData, false)
	if _, uErr := a.Srv().Store().User().GetByUsername(username); uErr == nil {
		username = astrictauth.DeriveUsername(email, member.Name, authData, true)
	}

	user := &model.User{
		Email:         email,
		Username:      username,
		FirstName:     firstName,
		LastName:      lastName,
		AuthService:   astrictauth.AuthServiceName,
		AuthData:      &authData,
		Roles:         model.SystemUserRoleId,
		EmailVerified: true,
		Locale:        model.DefaultLocale,
	}

	saved, saveErr := a.Srv().Store().User().Save(rctx, user)
	if saveErr != nil {
		return nil, model.NewAppError("upsertAstrictUser", "app.user.save.app_error", nil, "", http.StatusInternalServerError).Wrap(saveErr)
	}

	if team, tErr := a.ensureAstrictDefaultTeam(rctx, saved.Id); tErr == nil && team != nil {
		_, _, _ = a.AddUserToTeam(rctx, team.Id, saved.Id, "")
	}

	return saved, nil
}

// StartAstrictMemberSync starts the background ticker that syncs Astrict project members into Mattermost.
func (s *Server) StartAstrictMemberSync() {
	client := s.AstrictAuthClient()
	if !client.Enabled() || !client.Configured() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.astrictSyncCancel = cancel

	go func() {
		// Short initial delay so HTTP listener and store are fully ready.
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}

		s.syncAstrictMembersOnce(ctx)

		ticker := time.NewTicker(client.Config().SyncInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.syncAstrictMembersOnce(ctx)
			}
		}
	}()
}

// StopAstrictMemberSync cancels the background Astrict member sync goroutine.
func (s *Server) StopAstrictMemberSync() {
	if s.astrictSyncCancel != nil {
		s.astrictSyncCancel()
		s.astrictSyncCancel = nil
	}
}

// SyncAstrictMembersNow triggers a rate-limited on-demand sync against Astrict's
// GET /workload/v1/members so Mattermost's member lists reflect fresh project membership.
func (a *App) SyncAstrictMembersNow(ctx context.Context) {
	if !a.AstrictAuthEnabled() {
		return
	}
	astrictOnDemandSyncMu.Lock()
	if time.Since(astrictLastSyncAt) < 10*time.Second {
		astrictOnDemandSyncMu.Unlock()
		return
	}
	astrictLastSyncAt = time.Now()
	astrictOnDemandSyncMu.Unlock()

	a.Srv().syncAstrictMembersOnce(ctx)
}

// InviteAstrictMembersByEmail invites or adds each email to the Astrict project via
// POST /workload/v1/members on behalf of the acting user. If Astrict immediately adds
// an existing organization member, the user is upserted in Mattermost and joined to teamID.
func (a *App) InviteAstrictMembersByEmail(
	rctx request.CTX,
	actingUserAssertion string,
	teamID string,
	emails []string,
) []*model.EmailInviteWithError {
	client := a.Srv().AstrictAuthClient()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	results := make([]*model.EmailInviteWithError, 0, len(emails))
	for _, rawEmail := range emails {
		email := model.NormalizeEmail(rawEmail)
		if email == "" {
			continue
		}
		res, status, errMsg, err := client.AddOrInviteMemberByEmail(ctx, actingUserAssertion, email, uuid.NewString())
		if err != nil {
			a.Log().Warn("Astrict member invitation request failed", mlog.String("email", email), mlog.Err(err))
			results = append(results, &model.EmailInviteWithError{
				Email: email,
				Error: model.NewAppError("InviteAstrictMembersByEmail", "api.team.invite_members.astrict_error", nil, errMsg, http.StatusServiceUnavailable),
			})
			continue
		}
		if errMsg != "" {
			results = append(results, &model.EmailInviteWithError{
				Email: email,
				Error: model.NewAppError("InviteAstrictMembersByEmail", "api.team.invite_members.astrict_error", nil, errMsg, status),
			})
			continue
		}

		// If Astrict immediately added an existing organization member, sync them into Mattermost now.
		if res != nil && res.UserID != nil && astrictauth.IsValidUUID(*res.UserID) {
			if member, mErr := client.GetMember(ctx, *res.UserID); mErr == nil && member != nil {
				if user, uErr := a.upsertAstrictUser(rctx, member); uErr == nil && user != nil {
					if teamID != "" {
						_, _, _ = a.AddUserToTeam(rctx, teamID, user.Id, "")
					}
					if defTeam, tErr := a.ensureAstrictDefaultTeam(rctx, user.Id); tErr == nil && defTeam != nil && defTeam.Id != teamID {
						_, _, _ = a.AddUserToTeam(rctx, defTeam.Id, user.Id, "")
					}
				}
			}
		}

		results = append(results, &model.EmailInviteWithError{
			Email: email,
			Error: nil,
		})
	}
	return results
}

func (s *Server) syncAstrictMembersOnce(ctx context.Context) {
	client := s.AstrictAuthClient()
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	members, err := client.ListMembers(reqCtx)
	if err != nil {
		s.Log().Warn("Astrict member directory sync failed", mlog.Err(err))
		return
	}

	a := New(ServerConnector(s.Channels()))
	rctx := request.EmptyContext(s.Log())

	activeIDs := make(map[string]bool, len(members))
	for i := range members {
		m := &members[i]
		if !astrictauth.IsValidUUID(m.UserID) || strings.TrimSpace(m.Email) == "" {
			continue
		}
		activeIDs[m.UserID] = true
		user, appErr := a.upsertAstrictUser(rctx, m)
		if appErr != nil {
			s.Log().Warn("Failed to sync Astrict member", mlog.String("astrict_user_id", m.UserID), mlog.Err(appErr))
			continue
		}
		if team, tErr := a.ensureAstrictDefaultTeam(rctx, user.Id); tErr == nil && team != nil {
			_, _, _ = a.AddUserToTeam(rctx, team.Id, user.Id, "")
		}
	}

	// Deactivate any Astrict-managed Mattermost users who are no longer in the Astrict project.
	const pageSize = 200
	for page := 0; ; page++ {
		users, uErr := s.Store().User().GetAllProfiles(&model.UserGetOptions{
			Page:    page,
			PerPage: pageSize,
		})
		if uErr != nil {
			s.Log().Warn("Failed to list Mattermost users during Astrict sync", mlog.Err(uErr))
			return
		}
		for _, u := range users {
			if u.AuthService != astrictauth.AuthServiceName || u.AuthData == nil {
				continue
			}
			astrictID := strings.TrimSpace(*u.AuthData)
			if activeIDs[astrictID] {
				continue
			}
			if u.DeleteAt == 0 {
				client.InvalidateUser(astrictID)
				invalidateAstrictSessionCache(astrictID)
				if _, dErr := a.UpdateActive(rctx, u, false); dErr != nil {
					s.Log().Warn("Failed to deactivate removed Astrict member", mlog.String("user_id", u.Id), mlog.Err(dErr))
				}
				if rErr := a.RevokeAllSessions(rctx, u.Id); rErr != nil {
					s.Log().Warn("Failed to revoke sessions for removed Astrict member", mlog.String("user_id", u.Id), mlog.Err(rErr))
				}
			}
		}
		if len(users) < pageSize {
			break
		}
	}
}
