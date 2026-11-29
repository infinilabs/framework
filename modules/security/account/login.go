/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package account

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"infini.sh/framework/core/api"
	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/rate"
	"infini.sh/framework/core/security"
	"infini.sh/framework/core/util"
)

// ──────────────────────────────────────────────────────────────────────────
// Unified password login — POST /account/login
//
// This is the framework-level login endpoint shared by all applications. It
// works with any registered AuthenticationBackend (static, native, ...) via
// security.GetUserByLogin, performs bcrypt password verification, and creates
// a JWT session via security.AddUserToSession.
//
// Request (JSON):  {"login": "<username or email>", "password": "<password>"}
// Response (200):  {"access_token": "<jwt>", "expire_in": <unix>, "status": "ok"}
// Errors:          400 (bad request), 401 (authentication failed),
//                  429 (rate limited), 500 (lookup, password hash, or session failure)
//
// Rate limiting: 10 attempts per minute per client IP.
// ──────────────────────────────────────────────────────────────────────────

func init() {
	// Register lazily, after config is parsed — init() itself runs at import
	// time, before the security module's config is loaded, so the gate cannot
	// happen directly here. RegisterFuncBeforeSetup fires once config is ready.
	//
	// Only expose password login when at least one password-based backend is
	// enabled. Deployments using only oauth/access_token never register this
	// route, so they present no password-bruteforce surface. Same pattern as
	// the access_token endpoints (access_token/authentication.go).
	global.RegisterFuncBeforeSetup(func() {
		auth := global.Env().SystemConfig.WebAppConfig.Security.Authentication
		if !auth.Static.Enabled && !auth.Native.Enabled {
			return
		}
		// AllowPublicAccess: the login endpoint must be reachable without an
		// existing session.
		api.HandleUIMethod(api.POST, "/account/login", Login, api.AllowPublicAccess(), api.AllowOPTIONSS(), api.Feature(api.FeatureCORS))
	})
}

// loginRequest is the JSON body for POST /account/login.
type loginRequest struct {
	Login    string `json:"login"`    // username or email
	Password string `json:"password"` // plaintext password
}

// Login handles password-based authentication.
func Login(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	if !api.IsAuthEnable() {
		api.WriteError(w, "auth is not enabled", http.StatusInternalServerError)
		return
	}

	// Rate limit: 10 login attempts per minute per client IP.
	clientIP := util.ClientIP(r)
	if !rate.GetRateLimiter("login", clientIP, 10, 10, 1*time.Minute).Allow() {
		api.WriteError(w, "too many login attempts, please try again later", http.StatusTooManyRequests)
		return
	}

	var req loginRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		api.WriteError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	login := strings.TrimSpace(req.Login)
	password := req.Password
	if login == "" || password == "" {
		api.WriteError(w, "login and password are required", http.StatusBadRequest)
		return
	}

	// Look up the account and its authentication provider.
	provider, account, err := security.GetUserByLogin(login)
	if err != nil {
		if errors.Is(err, security.ErrUserNotFound) {
			api.WriteError(w, "account not found", http.StatusUnauthorized)
		} else {
			api.WriteError(w, "account lookup failed", http.StatusInternalServerError)
		}
		return
	}

	// Verify the password against the stored bcrypt hash.
	if account.Password == "" {
		api.WriteError(w, "password is not set", http.StatusUnauthorized)
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(account.Password), []byte(password)); err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			api.WriteError(w, "invalid password", http.StatusUnauthorized)
		} else {
			api.WriteError(w, "password verification failed", http.StatusInternalServerError)
		}
		return
	}

	// Build the session info from the verified account.
	sessionInfo := &security.UserSessionInfo{
		Provider: provider,
		Login:    login,
		Roles:    account.Roles,
	}
	sessionInfo.SetUserID(account.ID)

	// Create the session: generates a JWT (24h) and stores it in the session
	// cookie. Subsequent requests are authenticated by the session_token
	// auth filter provider (priority 10).
	tokenErr, token := security.AddUserToSession(w, r, sessionInfo)
	if tokenErr != nil {
		api.WriteError(w, "failed to create session", http.StatusInternalServerError)
		return
	}

	api.WriteJSON(w, token, http.StatusOK)
}
