// Copyright (c) 2026 Astrict. All Rights Reserved.
// See LICENSE.txt for license information.

package astrictauth

import (
	"sort"
	"strings"

	"github.com/mattermost/mattermost/server/public/model"
)

const (
	// PermChatAdmin grants full Mattermost system administration (system_admin).
	PermChatAdmin = "app.chat.admin"

	// PermChatTeamCreate grants permission to create Mattermost teams.
	PermChatTeamCreate = "app.chat.team.create"

	// PermChatChannelCreate grants permission to create public and private channels.
	PermChatChannelCreate = "app.chat.channel.create"

	// PermChatChannelManage grants permission to manage, rename, archive, and delete channels.
	PermChatChannelManage = "app.chat.channel.manage"
)

var (
	channelCreatePerms = map[string]bool{
		model.PermissionCreatePublicChannel.Id:  true,
		model.PermissionCreatePrivateChannel.Id: true,
	}

	channelManagePerms = map[string]bool{
		model.PermissionManagePublicChannelProperties.Id:  true,
		model.PermissionManagePrivateChannelProperties.Id: true,
		model.PermissionDeletePublicChannel.Id:            true,
		model.PermissionDeletePrivateChannel.Id:           true,
		model.PermissionManagePublicChannelMembers.Id:     true,
		model.PermissionManagePrivateChannelMembers.Id:    true,
	}
)

// IsSystemAdmin reports whether Astrict grants system-admin privileges to the user.
func IsSystemAdmin(perms map[string]bool) bool {
	return perms[PermChatAdmin]
}

// MattermostRoles returns the space-delimited Mattermost user roles string for the given Astrict permissions.
func MattermostRoles(perms map[string]bool) string {
	if IsSystemAdmin(perms) {
		return model.SystemAdminRoleId + " " + model.SystemUserRoleId
	}
	return model.SystemUserRoleId
}

// IsManagedPermission reports whether a Mattermost permission ID is directly controlled by Astrict access.yaml.
func IsManagedPermission(permID string) bool {
	return permID == model.PermissionCreateTeam.Id ||
		channelCreatePerms[permID] ||
		channelManagePerms[permID]
}

// AllowsPermission evaluates a Mattermost permission ID against Astrict app.* permissions.
// If handled is false, callers fall back to Mattermost's standard team/channel membership RBAC.
func AllowsPermission(perms map[string]bool, permID string) (allowed bool, handled bool) {
	if IsSystemAdmin(perms) {
		return true, true
	}
	if permID == model.PermissionCreateTeam.Id {
		return perms[PermChatTeamCreate], true
	}
	if channelCreatePerms[permID] {
		return perms[PermChatChannelCreate], true
	}
	if channelManagePerms[permID] {
		return perms[PermChatChannelManage], true
	}
	return false, false
}

// SerializePermissions encodes a permission set into a deterministic comma-separated string for Session.Props.
func SerializePermissions(perms map[string]bool) string {
	if len(perms) == 0 {
		return ""
	}
	keys := make([]string, 0, len(perms))
	for k, ok := range perms {
		if ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// ParsePermissions decodes the comma-separated permission set stored in Session.Props.
func ParsePermissions(raw string) map[string]bool {
	out := make(map[string]bool)
	if raw == "" {
		return out
	}
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out[part] = true
		}
	}
	return out
}
