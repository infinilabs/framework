/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package filters

import (
	"net/http"

	log "github.com/cihub/seelog"
	"infini.sh/framework/core/api"
	common "infini.sh/framework/core/api/common"
	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/errors"
	"infini.sh/framework/core/security"
	"infini.sh/framework/core/util"
)

func init() {
	api.RegisterUIFilter(&PermissionFilter{})
}

type PermissionFilter struct {
	api.Handler
}

func (f *PermissionFilter) GetPriority() int {
	return 500
}

func (f *PermissionFilter) ApplyFilter(
	method string,
	pattern string,
	options *api.HandlerOptions,
	next httprouter.Handle,
) httprouter.Handle {

	if options == nil || options.RequirePermission == nil || len(options.RequirePermission) == 0 || !common.IsAuthEnable() {
		log.Debug(method, ",", pattern, ",skip permission check")
		return next
	}

	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {

		reqUser, err := security.GetUserFromContext(r.Context())
		if reqUser == nil || err != nil {
			log.Warn("UI permission check rejected unauthenticated request: method=", method,
				", route=", pattern, ", path=", r.URL.Path, ", error=", err)
			o := api.PrepareErrorJson("invalid login", 401)
			f.WriteJSON(w, o, 401)
			return
		}

		//bypass admin
		if reqUser.Roles != nil && util.AnyInArrayEquals(reqUser.Roles, security.RoleAdmin) {
			next(w, r, ps)
			return
		}

		//for API Token based session, there is maybe only a subset of user's permission
		if reqUser.UserAssignedPermission == nil || reqUser.UserAssignedPermission.NeedRefresh() {
			reqUser.UserAssignedPermission = security.GetUserPermissions(reqUser)
		}

		if reqUser.UserAssignedPermission == nil {
			log.Warn("UI permission check failed: method=", method,
				", route=", pattern, ", path=", r.URL.Path,
				", user_id=", reqUser.UserID, ", login=", reqUser.Login,
				", provider=", reqUser.Provider, ", roles=", reqUser.Roles,
				", required_permissions=", options.RequirePermission,
				", reason=resolved permission set is nil")
			f.WriteErrorObject(w, errors.Errorf("permission [%v] not allowed: permission set is unavailable", options.RequirePermission), http.StatusForbidden)
			return
		}

		requiredIDs := security.MustRegisterPermissionByKeys(options.RequirePermission)
		missingPermissions := make([]security.PermissionKey, 0, len(options.RequirePermission))
		for i, permissionID := range requiredIDs {
			if !reqUser.UserAssignedPermission.ValidateFor(permissionID) {
				missingPermissions = append(missingPermissions, options.RequirePermission[i])
			}
		}

		if len(missingPermissions) == 0 {
			next(w, r, ps)
			return
		}

		log.Warn("UI permission denied: method=", method,
			", route=", pattern, ", path=", r.URL.Path,
			", user_id=", reqUser.UserID, ", login=", reqUser.Login,
			", provider=", reqUser.Provider, ", roles=", reqUser.Roles,
			", required_permissions=", options.RequirePermission,
			", missing_permissions=", missingPermissions,
			", granted_permission_count=", len(reqUser.UserAssignedPermission.GetPermissionKeys()),
			", permission_version=", reqUser.UserAssignedPermission.PermissionVersion)
		f.WriteErrorObject(w, errors.Errorf("permission [%v] not allowed", missingPermissions), http.StatusForbidden)
	}
}
