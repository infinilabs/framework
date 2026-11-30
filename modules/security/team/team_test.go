/* Copyright © INFINI Ltd. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package team

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/orm"
	"infini.sh/framework/core/util"
	esorm "infini.sh/framework/modules/elastic/orm"
)

// TestMemberMatches keeps account IDs and logins in separate namespaces.
func TestMemberMatches(t *testing.T) {
	for _, tc := range []struct {
		member    MemberId
		id, login string
		match     bool
	}{
		{MemberId{MemberKindUserID, "alice"}, "alice", "bob", true},
		{MemberId{MemberKindLogin, "bob"}, "alice", "bob", true},
		{MemberId{MemberKindUserID, "bob"}, "alice", "bob", false},
		{MemberId{MemberKindLogin, "alice"}, "alice", "bob", false},
		{MemberId{MemberKindLogin, "display-name"}, "alice", "bob", false},
		{MemberId{MemberKindLogin, ""}, "", "", false},
		{MemberId{"name", "alice"}, "alice", "alice", false},
	} {
		require.Equal(t, tc.match, memberMatches(tc.member, tc.id, tc.login), "%+v", tc)
	}
}

// TestNormalizeMembers trims and deduplicates values while preserving distinct reference kinds.
func TestNormalizeMembers(t *testing.T) {
	members, err := normalizeMembers([]MemberId{{MemberKindUserID, " alice "}, {MemberKindUserID, "alice"}, {MemberKindLogin, "alice"}})
	require.NoError(t, err)
	require.Equal(t, []MemberId{{MemberKindUserID, "alice"}, {MemberKindLogin, "alice"}}, members)
}

// TestInvalidTeamMembers rejects the whole request before accessing storage.
func TestInvalidTeamMembers(t *testing.T) {
	handler := &APIHandler{}
	for _, payload := range []string{`{"name":"team","members":["alice"]}`, `{"name":"team","members":[{"kind":"name","value":"alice"}]}`, `{"name":"team","members":[{"kind":"login","value":" "}]}`} {
		for _, method := range []string{http.MethodPost, http.MethodPut} {
			req := httptest.NewRequest(method, "/security/teams/team", strings.NewReader(payload))
			response := httptest.NewRecorder()
			if method == http.MethodPost {
				handler.create(response, req, nil)
			} else {
				handler.update(response, req, httprouter.Params{{Key: "id", Value: "team"}})
			}
			require.Equal(t, http.StatusBadRequest, response.Code)
		}
	}
}

type teamSearchBackend struct {
	orm.ORM
	search func(*orm.Context, *orm.QueryBuilder) (*orm.SearchResult, error)
}

func (b *teamSearchBackend) SearchV2(ctx *orm.Context, qb *orm.QueryBuilder) (*orm.SearchResult, error) {
	return b.search(ctx, qb)
}

// TestTeamPagination ignores approximate totals and uses unfiltered page lengths.
func TestTeamPagination(t *testing.T) {
	backend := &teamSearchBackend{}
	orm.Register(t.TempDir(), backend)
	for _, list := range []bool{false, true} {
		calls := 0
		backend.search = func(ctx *orm.Context, qb *orm.QueryBuilder) (*orm.SearchResult, error) {
			calls++
			require.Equal(t, (calls-1)*500, qb.FromVal())
			count := 500
			if calls == 2 {
				count = 1
			}
			hits := make([]util.MapStr, count)
			for i := range hits {
				members := []MemberId{{MemberKindUserID, "other"}}
				if calls == 2 {
					members = []MemberId{{MemberKindLogin, "alice"}}
				}
				hits[i] = util.MapStr{"_id": fmt.Sprintf("%d-%d", calls, i), "_source": util.MapStr{"members": members}}
			}
			return &orm.SearchResult{Status: 200, Payload: util.MustToJSONBytes(util.MapStr{"hits": util.MapStr{
				"total": util.MapStr{"value": 0, "relation": "gte"}, "hits": hits}})}, nil
		}
		if list {
			teams, err := List(orm.NewContext().DirectReadAccess())
			require.NoError(t, err)
			require.Len(t, teams, 501)
		} else {
			ids, err := TeamIDsForUser("user-id", "alice")
			require.NoError(t, err)
			require.Equal(t, []string{"2-0"}, ids)
		}
		require.Equal(t, 2, calls)
	}
}

// TestMembershipQuery binds each kind and value within the same nested member.
func TestMembershipQuery(t *testing.T) {
	backend := &teamSearchBackend{}
	orm.Register(t.TempDir(), backend)
	for _, identity := range []struct {
		id, login  string
		conditions string
	}{
		{"ID", "", `{"nested":{"path":"members","query":{"bool":{"must":[{"term":{"members.kind":{"value":"user_id"}}},{"term":{"members.value":{"value":"ID"}}}]}}}}`},
		{"", "Login", `{"nested":{"path":"members","query":{"bool":{"must":[{"term":{"members.kind":{"value":"login"}}},{"term":{"members.value":{"value":"Login"}}}]}}}}`},
	} {
		calls := 0
		backend.search = func(_ *orm.Context, qb *orm.QueryBuilder) (*orm.SearchResult, error) {
			calls++
			query := esorm.BuildQueryDSL(qb)["query"]
			require.JSONEq(t, identity.conditions, util.MustToJSON(query))
			return &orm.SearchResult{Status: 200, Payload: []byte(`{"hits":{"hits":[]}}`)}, nil
		}
		ids, err := TeamIDsForUser(identity.id, identity.login)
		require.NoError(t, err)
		require.Empty(t, ids)
		require.Equal(t, 1, calls)
	}
	backend.search = func(*orm.Context, *orm.QueryBuilder) (*orm.SearchResult, error) {
		t.Fatal("empty identity must not query storage")
		return nil, nil
	}
	ids, err := TeamIDsForUser("", "")
	require.NoError(t, err)
	require.Empty(t, ids)
}
