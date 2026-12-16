// Copyright (c) 2026 Astrict. All Rights Reserved.
// See LICENSE.txt for license information.

package astrictauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

func TestGetMemberAndListMembers(t *testing.T) {
	const uid1 = "11111111-1111-1111-1111-111111111111"
	const uid2 = "22222222-2222-2222-2222-222222222222"
	const missing = "33333333-3333-3333-3333-333333333333"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-workload-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/workload/v1/members/" + uid1:
			_ = json.NewEncoder(w).Encode(Member{
				UserID: uid1,
				Name:   "Ada Lovelace",
				Email:  "ada@example.test",
			})
		case "/workload/v1/members/" + missing:
			w.WriteHeader(http.StatusNotFound)
		case "/workload/v1/members":
			offset := r.URL.Query().Get("offset")
			if offset == "0" {
				next := 1
				_ = json.NewEncoder(w).Encode(MemberPage{
					Members:    []Member{{UserID: uid1, Name: "Ada Lovelace", Email: "ada@example.test"}},
					Total:      2,
					NextOffset: &next,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(MemberPage{
				Members:    []Member{{UserID: uid2, Name: "Grace Hopper", Email: "grace@example.test"}},
				Total:      2,
				NextOffset: nil,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient(Config{
		Enabled:       true,
		APIURL:        srv.URL + "/workload/v1",
		WorkloadToken: "test-workload-token",
		CacheTTL:      time.Minute,
	})

	member, err := client.GetMember(context.Background(), uid1)
	if err != nil {
		t.Fatalf("GetMember unexpected error: %v", err)
	}
	if member.Email != "ada@example.test" || member.Name != "Ada Lovelace" {
		t.Fatalf("unexpected member: %+v", member)
	}

	if _, err := client.GetMember(context.Background(), missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	all, err := client.ListMembers(context.Background())
	if err != nil {
		t.Fatalf("ListMembers unexpected error: %v", err)
	}
	if len(all) != 2 || all[0].UserID != uid1 || all[1].UserID != uid2 {
		t.Fatalf("unexpected member list: %+v", all)
	}
}

func TestGetUserPermissionsCachesAndRespectsExpiry(t *testing.T) {
	const uid = "11111111-1111-1111-1111-111111111111"
	var calls atomic.Int32
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode([]AccessGrant{
			{Permission: PermChatAdmin, ValidUntil: &future},
			{Permission: PermChatTeamCreate, ValidUntil: &past},
		})
	}))
	defer srv.Close()

	client := NewClient(Config{
		Enabled:       true,
		APIURL:        srv.URL + "/workload/v1",
		WorkloadToken: "token",
		CacheTTL:      time.Minute,
	})

	perms, err := client.GetUserPermissions(context.Background(), uid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !perms[PermChatAdmin] || perms[PermChatTeamCreate] {
		t.Fatalf("unexpected perms: %+v", perms)
	}

	// Second call hits cache.
	_, err = client.GetUserPermissions(context.Background(), uid)
	if err != nil {
		t.Fatalf("unexpected cached error: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}

	// Invalidate forces refresh.
	client.InvalidateUser(uid)
	_, err = client.GetUserPermissions(context.Background(), uid)
	if err != nil {
		t.Fatalf("unexpected post-invalidate error: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", calls.Load())
	}
}

func TestPermissionsMappingAndDeriveUsername(t *testing.T) {
	adminPerms := map[string]bool{PermChatAdmin: true}
	if got := MattermostRoles(adminPerms); got != "system_admin system_user" {
		t.Fatalf("expected system_admin system_user, got %q", got)
	}
	if allowed, handled := AllowsPermission(adminPerms, model.PermissionCreatePublicChannel.Id); !allowed || !handled {
		t.Fatalf("expected admin to be allowed")
	}

	memberPerms := map[string]bool{PermChatChannelCreate: true}
	if got := MattermostRoles(memberPerms); got != "system_user" {
		t.Fatalf("expected system_user, got %q", got)
	}
	if allowed, handled := AllowsPermission(memberPerms, model.PermissionCreatePublicChannel.Id); !allowed || !handled {
		t.Fatalf("expected channel create to be allowed")
	}
	if allowed, handled := AllowsPermission(memberPerms, model.PermissionCreateTeam.Id); allowed || !handled {
		t.Fatalf("expected team create to be denied")
	}
	if allowed, handled := AllowsPermission(memberPerms, model.PermissionCreatePost.Id); allowed || handled {
		t.Fatalf("expected create_post to fall through to Mattermost RBAC")
	}

	if got := DeriveUsername("Ada.Lovelace+dev@example.com", "Ada", "11111111-1111-1111-1111-111111111111", false); got != "ada.lovelace.dev" {
		t.Fatalf("unexpected username: %q", got)
	}
	if got := DeriveUsername("admin@example.com", "Admin", "abcdef12-1111-1111-1111-111111111111", false); got != "admin-abcdef" {
		t.Fatalf("expected reserved name collision suffix, got %q", got)
	}
	if f, l := SplitName("Ada Augusta Lovelace"); f != "Ada" || l != "Augusta Lovelace" {
		t.Fatalf("unexpected split: %q %q", f, l)
	}
}
