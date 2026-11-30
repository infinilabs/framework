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

package account

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/security"
)

var loginClientSequence atomic.Uint32

type loginTestBackend struct {
	security.AuthenticationBackend
	account *security.UserAccount
	err     error
}

func (b *loginTestBackend) GetUserByLogin(string) (bool, *security.UserAccount, error) {
	return b.account != nil, b.account, b.err
}

// TestLoginFailures distinguishes missing accounts, password failures, and backend faults.
func TestLoginFailures(t *testing.T) {
	cfg := &global.Env().SystemConfig.WebAppConfig.Security
	enabled := cfg.Enabled
	cfg.Enabled = true
	t.Cleanup(func() { cfg.Enabled = enabled })

	backend := &loginTestBackend{}
	security.RegisterAuthenticationProvider("login-test", backend)
	t.Cleanup(func() { backend.account, backend.err = nil, nil })
	hash, err := bcrypt.GenerateFromPassword([]byte("Correct!Password123"), bcrypt.MinCost)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		account *security.UserAccount
		err     error
		status  int
		reason  string
	}{
		{name: "missing account", status: http.StatusUnauthorized, reason: "account not found"},
		{name: "backend fault", err: errors.New("storage unavailable"), status: http.StatusInternalServerError, reason: "account lookup failed"},
		{name: "password not set", account: &security.UserAccount{}, status: http.StatusUnauthorized, reason: "password is not set"},
		{name: "incorrect password", account: &security.UserAccount{Password: string(hash)}, status: http.StatusUnauthorized, reason: "invalid password"},
		{name: "invalid stored hash", account: &security.UserAccount{Password: "invalid hash"}, status: http.StatusInternalServerError, reason: "password verification failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend.account, backend.err = tc.account, tc.err
			req := httptest.NewRequest(http.MethodPost, "/account/login", strings.NewReader(`{"login":"alice","password":"Wrong!Password123"}`))
			// Each attempt gets a separate limiter, including repeated test runs.
			clientID := loginClientSequence.Add(1)
			req.RemoteAddr = fmt.Sprintf("[2001:db8::%x:%x]:1234", clientID>>16, clientID&0xffff)
			response := httptest.NewRecorder()
			Login(response, req, nil)
			require.Equal(t, tc.status, response.Code)
			var body struct {
				Error struct {
					Reason string `json:"reason"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.Equal(t, tc.reason, body.Error.Reason)
		})
	}
}
