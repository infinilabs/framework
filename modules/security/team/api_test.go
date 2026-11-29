// Copyright (C) INFINI Labs & INFINI LIMITED.
//
// The INFINI Framework is offered under the GNU Affero General Public License v3.0
// and as commercial software.
//
// For commercial licensing, contact us at:
//   - Website: infinilabs.com
//   - Email: hello@infini.ltd
//
// Open Source licensed under AGPL V3:
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

package team_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"infini.sh/framework/core/api"
	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/orm"
	"infini.sh/framework/core/security"
	"infini.sh/framework/core/security/filters"
	_ "infini.sh/framework/modules/security/orm_hooks"
	"infini.sh/framework/modules/security/team"
	"infini.sh/framework/modules/sqlite"
)

// TestMain installs the ownership hooks that application setup installs.
func TestMain(m *testing.M) {
	for _, setup := range global.GetFuncAfterSetup() {
		setup()
	}
	os.Exit(m.Run())
}

// TestTeamUpdateAuthorization checks route permissions with real ORM ownership hooks.
func TestTeamUpdateAuthorization(t *testing.T) {
	backend := &sqlite.SQLiteORM{Config: sqlite.SQLiteConfig{
		Enabled: true,
		DBPath:  filepath.Join(t.TempDir(), "teams.db"),
	}}
	require.NoError(t, backend.Open())
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	require.NoError(t, backend.RegisterSchemaWithName(team.Team{}, "security-team"))
	orm.Register(backend.Config.DBPath, backend)

	securityConfig := &global.Env().SystemConfig.WebAppConfig.Security
	wasEnabled := securityConfig.Enabled
	securityConfig.Enabled = true
	t.Cleanup(func() { securityConfig.Enabled = wasEnabled })

	updatePermission := security.GetSimplePermission("generic", "security:team", security.Update)
	var options *api.HandlerOptions
	var updateHandler httprouter.Handle
	api.WalkRegisteredUIMethodRoutes(func(route api.RegisteredUIMethodRoute) {
		if route.Route.Method == api.PUT && route.Route.Path == "/security/teams/:id" {
			updateHandler = route.Handler
			options = route.Options
		}
	})
	require.NotNil(t, updateHandler)
	filter := &filters.PermissionFilter{}
	update := filter.ApplyFilter(http.MethodPut, "/security/teams/:id", options, updateHandler)

	for _, tc := range []struct {
		name        string
		permissions []security.PermissionKey
		status      int
	}{
		{name: "authorized nonowner", permissions: []security.PermissionKey{updatePermission}, status: http.StatusOK},
		{name: "no update permission", status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := team.Team{Name: "original", Members: []team.MemberId{{team.MemberKindLogin, "alice"}}}
			original.ID = strings.ReplaceAll(tc.name, " ", "-")
			original.SetOwnerID("owner")
			require.NoError(t, orm.Create(orm.NewContext().DirectAccess(), &original))
			req := httptest.NewRequest(http.MethodPut, "/security/teams/"+original.ID, strings.NewReader(
				`{"id":"spoofed","name":"updated","members":[{"kind":"login","value":"bob"}],"_system":{"owner_id":"spoofed"}}`))
			user := &security.UserSessionInfo{
				UserID:                 "delegate",
				UserAssignedPermission: security.NewUserAssignedPermission(tc.permissions, nil),
			}
			req = req.WithContext(security.AddUserToContext(req.Context(), user))
			response := httptest.NewRecorder()
			update(response, req, httprouter.Params{{Key: "id", Value: original.ID}})
			require.Equal(t, tc.status, response.Code, response.Body.String())

			stored := team.Team{}
			stored.ID = original.ID
			exists, err := backend.Get(orm.NewContext(), &stored)
			require.NoError(t, err)
			require.True(t, exists)
			require.Equal(t, "owner", stored.GetOwnerID())
			if tc.status == http.StatusOK {
				require.Equal(t, "updated", stored.Name)
				require.Equal(t, []team.MemberId{{team.MemberKindLogin, "bob"}}, stored.Members)

				ctx := orm.NewContextWithParent(req.Context()).DirectReadAccess()
				stored.Name = "unauthorized ORM update"
				require.EqualError(t, orm.Update(ctx, &stored), "invalid data access")
			} else {
				require.Equal(t, original.Name, stored.Name)
				require.Equal(t, original.Members, stored.Members)
			}
		})
	}
}

// TestStoredMembership matches typed identities through the SQLite ORM query path.
func TestStoredMembership(t *testing.T) {
	backend := &sqlite.SQLiteORM{Config: sqlite.SQLiteConfig{Enabled: true, DBPath: filepath.Join(t.TempDir(), "membership.db")}}
	require.NoError(t, backend.Open())
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	require.NoError(t, backend.RegisterSchemaWithName(team.Team{}, "security-team"))
	orm.Register(backend.Config.DBPath, backend)
	for id, members := range map[string][]team.MemberId{
		"by-id":      {{team.MemberKindUserID, "alice-id"}},
		"by-login":   {{team.MemberKindLogin, "alice"}},
		"wrong-kind": {{team.MemberKindUserID, "alice"}, {team.MemberKindLogin, "alice-id"}},
	} {
		group := team.Team{Name: id, Members: members}
		group.ID = id
		require.NoError(t, orm.Create(orm.NewContext().DirectAccess(), &group))
	}
	ids, err := team.TeamIDsForUser("alice-id", "alice")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"by-id", "by-login"}, ids)
	ids, err = team.TeamIDsForUser("absent", "absent")
	require.NoError(t, err)
	require.Empty(t, ids)
}
