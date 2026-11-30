/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package share

import (
	"fmt"
	"sort"
	"strings"
	"time"

	log "github.com/cihub/seelog"
	"infini.sh/framework/core/elastic"
	"infini.sh/framework/core/errors"
	"infini.sh/framework/core/event"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/orm"
	"infini.sh/framework/core/security"
	"infini.sh/framework/core/util"
	"infini.sh/framework/modules/security/team"
)

// SharingService handles core sharing operations
type SharingService struct{}

// NewSharingService creates a new sharing service
func NewSharingService() *SharingService {
	return &SharingService{}
}

func NewResourceEntity(resourceType string, resourceID string, resourcePath string) ResourceEntity {
	r := ResourceEntity{}
	r.ResourceType = resourceType
	r.ResourceID = resourceID
	r.ResourceFullPath = resourcePath
	return r
}

// BuildEffectiveInheritedRules returns the most specific (effective) permission rules
// for all principals that apply to the given targetPath.
func BuildEffectiveInheritedRules(rules []SharingRecord, targetPath string, debug bool) *SharingRecord {
	if len(rules) == 0 {
		return nil
	}

	// Only consider rules that apply to (or contain) the target path
	applicable := make([]SharingRecord, 0, len(rules))
	for _, r := range rules {
		if !r.ResourceIsFolder {
			continue
		}
		// Example: rule.ResourceFullPath = "/Users/medcl/Downloads/"
		if strings.HasPrefix(targetPath, r.ResourceFullPath) {
			applicable = append(applicable, r)
		} else if debug {
			log.Debugf("Skipping unrelated rule %v (does not apply to %v)", r.ResourceFullPath, targetPath)
		}
	}

	if len(applicable) == 0 {
		if debug {
			log.Debugf("No applicable rules found for targetPath: %v", targetPath)
		}
		return nil
	}

	// Sort by longest path first (most specific)
	sort.SliceStable(applicable, func(i, j int) bool {
		return len(applicable[i].ResourceFullPath) > len(applicable[j].ResourceFullPath)
	})

	// Take the most specific applicable rule
	base := applicable[0]

	// If it’s exactly for this folder, it’s a direct rule
	if base.ResourceFullPath == targetPath {
		if debug {
			log.Debugf("🏁 direct rule matched for %v: %v", targetPath, util.ToJson(base, true))
		}
		return &base
	}

	// Otherwise, create an inherited version of the rule
	rule := base
	rule.ResourceType = base.ResourceType
	rule.ResourceID = base.ResourceID
	rule.ResourceParentPath = base.ResourceParentPath
	rule.InheritedType = InheritedTypeParentFolder
	rule.Via = ViaInherit
	rule.InheritedFromFolder = base.ResourceFullPath
	rule.InheritedFrom = base.ResourceID
	rule.ResourceFullPath = targetPath
	rule.GrantedBy = ""
	rule.ResourceParentPathReversed = ""
	rule.ResourceIsFolder = true
	rule.System = nil
	rule.ID = "N/A"

	if debug {
		log.Debugf("🌿 inherited rule generated for %v from %v", targetPath, base.ResourceFullPath)
	}

	return &rule
}

// GetUserExplicitEffectivePermission gets the effective permission for a user on a resource, NOTICE: user can be owner, so there is no sharing rules
func (s *SharingService) GetUserExplicitEffectivePermission(user *security.UserSessionInfo, r ResourceEntity) (SharingPermission, error) {
	userID := user.MustGetUserID()

	ctx := orm.NewContext()
	req := []ResourceEntity{}
	req = append(req, r)
	shares, err := s.BatchGetShares(ctx, user, req)
	if err != nil {
		log.Errorf("get user %v permission %v for resource %v/%v", userID, 0, r.ResourceType, r.ResourceID)
		return None, err
	}
	if global.Env().IsDebug {
		log.Trace(util.ToJson(shares, true))
	}
	shares, err = s.MergeWithTeamRules(user, shares)
	if err != nil {
		return None, err
	}
	if global.Env().IsDebug {
		log.Trace("after merge: ", util.ToJson(shares, true))
	}
	// Return the highest permission level
	maxPermission := None // Default to none
	for _, share := range shares {
		//let's double check
		if share.ResourceID != r.ResourceID {
			return None, errors.New("invalid sharing record, resource_id is not correct")
		}
		if share.Permission > maxPermission {
			maxPermission = share.Permission
		}
	}

	log.Debugf("user: %v, permission: %v for resource:%v/%v /# %v share records", userID, maxPermission, r.ResourceType, r.ResourceID, len(shares))

	return maxPermission, err
}

// BatchGetShares returns all current shares for a resource, if the user is not nil, then only filter permissions for this user only
func (s *SharingService) BatchGetShares(ctx *orm.Context, user *security.UserSessionInfo, req []ResourceEntity) ([]SharingRecord, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}

	orm.WithModel(ctx, &SharingRecord{})
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	// Handle URL query args, convert to query builder
	builder := orm.NewQuery()
	builder.Size(1000)
	paths := map[string]map[string][]ResourceEntity{} //datasourceID -> Path

	datasourceIDs := []string{}
	reqs := map[string]ResourceEntity{}
	for _, v := range req {

		if v.ResourceType == "" || v.ResourceID == "" {
			return nil, errors.New("resource type can't be empty")
		}

		//group resources by resource's parent path
		//only handle `datasource` for nested inherited permission
		if v.ResourceCategoryType == "datasource" {
			if v.ResourceCategoryID != "" && v.ResourceParentPath != "" {
				x, ok := paths[v.ResourceCategoryID]
				if !ok {
					datasourceIDs = append(datasourceIDs, v.ResourceCategoryID)
					x = map[string][]ResourceEntity{}
				}
				list := x[v.ResourceParentPath]
				list = append(list, v)
				x[v.ResourceParentPath] = list
				paths[v.ResourceCategoryID] = x
			}
		}

		reqs[v.ResourceID] = v
		x := orm.MustQuery(orm.TermQuery("resource_type", v.ResourceType), orm.TermQuery("resource_id", v.ResourceID))

		if v.ResourceParentPath != "" {
			x.MustClauses = append(x.MustClauses, orm.TermQuery("resource_parent_path", v.ResourceParentPath))
		}

		if user != nil {
			boolQ := orm.BooleanQuery()
			boolQ.Parameter("minimum_should_match", 1)
			boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", user.MustGetUserID()), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

			if len(teamsID) > 0 {
				boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
			}

			//add user's scope filter, either user's id or user's team
			x.MustClauses = append(x.MustClauses, boolQ)
		}

		builder.Should(x)
	}
	builder.MinimumShouldMatch(1)

	//directly sharing rules
	docs := []SharingRecord{}
	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &docs, builder, nil)
	if err != nil {
		return nil, errors.Errorf("failed to search shares: %v", err)
	}

	//for datasource only right now
	datasourceLevelShares := map[string][]SharingRecord{} //datasource_id -> rules
	if len(datasourceIDs) > 0 {
		//get all rules for these datasources
		rules, err := s.GetResourcePermissions(user, "datasource", datasourceIDs)
		if err != nil {
			return nil, err
		}
		for _, v := range rules {
			ruleArray, ok := datasourceLevelShares[v.ResourceID]
			if !ok {
				ruleArray = []SharingRecord{}
			}
			ruleArray = append(ruleArray, v)
			datasourceLevelShares[v.ResourceID] = ruleArray
		}
	}

	//if we have paths need to check
	if len(paths) > 0 {

		resourcesDirectPermission := map[string]SharingRecord{} //resource_key->user_key->SharingRecord

		//handle directly shared rules, it should be have only record for each resource
		for _, doc := range docs {
			resourcesDirectPermission[doc.GetResourceKey()+doc.GetPrincipalKey()] = doc
		}

		//now we need to get all path based permissions under these folder
		//datasource -> path -> path -> path ...
		for datasourceID, v := range paths {
			//log.Error("let's walk these paths for datasource:", datasourceID)
			for p, list := range v {
				var rules []SharingRecord
				resourceType := "document" //it should be documents only, since we only support this kind of logic for documents inside datasource
				var globalShareMustFilters = []*orm.Clause{}
				globalShareMustFilters = append(globalShareMustFilters, orm.TermQuery("resource_category_type", "datasource")) //fixed use case
				globalShareMustFilters = append(globalShareMustFilters, orm.TermQuery("resource_category_id", datasourceID))
				globalShareMustFilters = append(globalShareMustFilters, orm.TermQuery("resource_is_folder", true))

				rules, err = GetSharingRulesV2(user, resourceType, "", p, globalShareMustFilters)
				if err != nil {
					return nil, err
				}
				inheritedPermissionRules := map[string]SharingRecord{}
				if len(rules) > 0 {
					// Sort by longest path first → most specific
					sort.Slice(rules, func(i, j int) bool {
						return len(rules[i].ResourceFullPath) > len(rules[j].ResourceFullPath)
					})

					//keep all inherited permissions all the way
					for _, r := range rules {
						_, ok1 := inheritedPermissionRules[r.GetPrincipalKey()]
						if !ok1 {
							inheritedPermissionRules[r.GetPrincipalKey()] = r
						}
					}
				}

				for _, x := range list {

					//handle inherited permissions
					if len(inheritedPermissionRules) > 0 {
						for principalKey, rule := range inheritedPermissionRules {
							_, ok := resourcesDirectPermission[x.GetResourceKey()+principalKey]
							if !ok { //check if there is already some rule for the same resource and the same PrincipalKey
								rule.ResourceType = x.ResourceType
								rule.ResourceID = x.ResourceID
								rule.ResourceParentPath = x.ResourceParentPath
								rule.InheritedType = InheritedTypeParentFolder
								rule.Via = ViaInherit
								rule.InheritedFromFolder = rule.ResourceFullPath
								rule.InheritedFrom = rule.ResourceID
								rule.ResourceFullPath = x.ResourceFullPath
								rule.GrantedBy = ""
								rule.ResourceParentPathReversed = ""
								rule.ResourceIsFolder = false
								rule.System = nil
								rule.ID = "N/A"

								//save this rule back to map
								resourcesDirectPermission[x.GetResourceKey()+principalKey] = rule
								docs = append(docs, rule)
							}
						}
					}

					//if the resource contains datasource level rules, we need to merge into results
					//no matter if have any inherit or direct associated with these resource or not
					if len(datasourceLevelShares) > 0 {
						if perm, ok := datasourceLevelShares[datasourceID]; ok {
							for _, rule := range perm {
								_, ok := resourcesDirectPermission[x.GetResourceKey()+rule.GetPrincipalKey()]
								if !ok {
									rule.ResourceType = x.ResourceType
									rule.ResourceID = x.ResourceID
									rule.ResourceParentPath = x.ResourceParentPath
									rule.InheritedType = InheritedTypeParentFolder
									rule.Via = ViaInherit
									rule.InheritedFromFolder = rule.ResourceFullPath
									rule.InheritedFrom = rule.ResourceID
									rule.ResourceFullPath = x.ResourceFullPath
									rule.GrantedBy = ""
									rule.ResourceParentPathReversed = ""
									rule.ResourceIsFolder = false
									rule.System = nil
									rule.ID = "N/A"
									docs = append(docs, rule)
								}
							}
						}
					}
				}
			}
		}
	}

	return docs, nil
}

// MergeWithTeamRules adds user rules inherited from the account's current teams.
func (s *SharingService) MergeWithTeamRules(user *security.UserSessionInfo, docs []SharingRecord) ([]SharingRecord, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}
	//handle team specific share, merge with user's share rules
	//user based rule have higher priority than team based rule

	// if user is nil, there is no user/team context to merge; return docs as-is
	if user == nil {
		return docs, nil
	}
	//merge with user's team level's rule
	if len(teamsID) > 0 {
		//build user level map
		users := map[string]SharingPermission{}
		for _, doc := range docs {
			if doc.PrincipalType == security.PrincipalTypeUser {
				rk := fmt.Sprintf("%v_%v_%v", doc.ResourceType, doc.ResourceID, doc.PrincipalID)
				v, ok := users[rk]
				if ok {
					//keep higher permission
					if v < doc.Permission {
						users[rk] = doc.Permission
					}
				} else {
					users[rk] = doc.Permission
				}
			}
		}

		currentUserID := user.MustGetUserID()
		//check each rule
		for _, base := range docs {
			//the rules are related to this user's team
			if base.PrincipalType == security.PrincipalTypeTeam && util.ContainsAnyInArray(base.PrincipalID, teamsID) {
				//if the user have specific rule for this resource, then skip, or add a new inherited rule for this user
				rk := fmt.Sprintf("%v_%v_%v", base.ResourceType, base.ResourceID, currentUserID)
				//add only if no user level rule exists
				if _, ok := users[rk]; !ok {
					rule := base
					rule.PrincipalID = user.MustGetUserID()
					rule.PrincipalType = security.PrincipalTypeUser
					rule.Via = ViaInherit
					rule.InheritedType = InheritedTypeTeam
					rule.InheritedFrom = base.PrincipalID
					rule.GrantedBy = base.PrincipalDisplayName
					rule.ResourceIsFolder = base.ResourceIsFolder
					rule.System = nil
					rule.ID = "N/A"
					docs = append(docs, rule)
				} else {
					log.Debug("user level rule exists, skip team level rule")
				}
			}
		}

		if global.Env().IsDebug {
			log.Trace(util.ToJson(docs, true))
		}
	}
	return docs, nil
}

type SharingResponse struct {
}

func cloneShareContext(ctx *orm.Context) *orm.Context {
	if ctx != nil && ctx.Context != nil {
		cloned := orm.NewContextWithParent(ctx.Context)
		cloned.Refresh = ctx.Refresh
		cloned.PermissionScope(ctx.GetIntOrDefault(orm.PermissionCheckingScope, security.PermissionScopePlatform))
		return cloned
	}

	cloned := orm.NewContext()
	cloned.PermissionScope(security.PermissionScopePlatform)
	return cloned
}

func buildSharingRecordID(ctx *orm.Context, user *security.UserSessionInfo, share *SharingRecord) string {
	parts := []string{}
	for _, ext := range getRuntimeExtensions() {
		if ext.BuildIdentityScope != nil {
			parts = append(parts, ext.BuildIdentityScope(ctx, user, share)...)
		}
	}
	parts = append(parts,
		share.ResourceCategoryType,
		share.ResourceCategoryID,
		share.ResourceType,
		share.ResourceID,
		fmt.Sprintf("%t", share.ResourceIsFolder),
		share.ResourceParentPath,
		share.ResourceFullPath,
		share.PrincipalType,
		share.PrincipalID,
	)
	return util.MD5digest(strings.Join(parts, "|"))
}

func validateResolvedResource(ctx *orm.Context, user *security.UserSessionInfo, resource *ResolvedResource) error {
	for _, ext := range getRuntimeExtensions() {
		if ext.ValidateResolvedResource != nil {
			if err := ext.ValidateResolvedResource(ctx, user, resource); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateResolvedPrincipal(ctx *orm.Context, user *security.UserSessionInfo, principalType string, principalID string, principal *ResolvedPrincipal) error {
	for _, ext := range getRuntimeExtensions() {
		if ext.ValidateResolvedPrincipal != nil {
			if err := ext.ValidateResolvedPrincipal(ctx, user, principalType, principalID, principal); err != nil {
				return err
			}
		}
	}
	return nil
}

func prepareShareForWrite(ctx *orm.Context, user *security.UserSessionInfo, resource *ResolvedResource, share *SharingRecord) error {
	for _, ext := range getRuntimeExtensions() {
		if ext.PrepareShareForWrite != nil {
			if err := ext.PrepareShareForWrite(ctx, user, resource, share); err != nil {
				return err
			}
		}
	}
	return nil
}

func prepareExistingShareUpdate(ctx *orm.Context, user *security.UserSessionInfo, share *SharingRecord) error {
	for _, ext := range getRuntimeExtensions() {
		if ext.PrepareExistingShareUpdate != nil {
			if err := ext.PrepareExistingShareUpdate(ctx, user, share); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SharingService) getShareByID(ctx *orm.Context, id string) (*SharingRecord, error) {
	if id == "" {
		return nil, nil
	}

	lookupCtx := cloneShareContext(ctx)
	lookupCtx.DirectReadAccess()
	lookupCtx.PermissionScope(security.PermissionScopePlatform)

	doc := &SharingRecord{}
	doc.SetID(id)
	exists, err := orm.GetWithSystemFields(lookupCtx, doc)
	if err != nil {
		if strings.Contains(err.Error(), "record not found") {
			return nil, nil
		}
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	return doc, nil
}

func (s *SharingService) resolveResource(ctx *orm.Context, resource ResourceEntity) (*ResolvedResource, error) {
	resolver := getResourceResolver(resource.ResourceType)
	if resolver == nil {
		return nil, errors.Errorf("no resource resolver registered for resource type: %v", resource.ResourceType)
	}

	resolved, err := resolver(ctx, resource)
	if err != nil {
		return nil, err
	}
	if resolved == nil || !resolved.Exists {
		return nil, errors.Errorf("resource not found: %v/%v", resource.ResourceType, resource.ResourceID)
	}
	if resolved.Resource.ResourceType == "" {
		resolved.Resource.ResourceType = resource.ResourceType
	}
	if resolved.Resource.ResourceID == "" {
		resolved.Resource.ResourceID = resource.ResourceID
	}
	if resolved.Resource.ResourceParentPath == "" {
		resolved.Resource.ResourceParentPath = util.NormalizeFolderPath(resource.ResourceParentPath)
	}
	return resolved, nil
}

func (s *SharingService) validatePrincipal(ctx *orm.Context, user *security.UserSessionInfo, principalType string, principalID string) error {
	resolver := getPrincipalResolver(principalType)
	if resolver == nil {
		return errors.Errorf("no principal resolver registered for principal type: %v", principalType)
	}

	resolved, err := resolver(ctx, principalID)
	if err != nil {
		return err
	}
	if resolved == nil || !resolved.Exists {
		return errors.Errorf("principal not found: %v/%v", principalType, principalID)
	}
	if err := validateResolvedPrincipal(ctx, user, principalType, principalID, resolved); err != nil {
		return err
	}
	return nil
}

func (s *SharingService) ensureShareManageAccess(user *security.UserSessionInfo, resource *ResolvedResource) error {
	if user == nil {
		return errors.New("invalid user info")
	}

	userID := user.MustGetUserID()
	if util.ContainsAnyInArray(security.RoleAdmin, user.Roles) {
		return nil
	}
	if resource != nil && resource.OwnerID == userID {
		return nil
	}

	perm, err := s.GetUserExplicitEffectivePermission(user, resource.Resource)
	if err != nil {
		return err
	}
	if perm < Share {
		return errors.Errorf("user %v is not allowed to manage shares for %v/%v", userID, resource.Resource.ResourceType, resource.Resource.ResourceID)
	}
	return nil
}

func emitShareAudit(userID string, action string, record *SharingRecord) {
	audit := &event.Audit{
		Timestamp: time.Now(),
		Metadata: event.AuditMetadata{
			Category: "security",
			Group:    "sharing",
			Action:   action,
			Outcome:  "success",
			UserID:   userID,
		},
		Fields: util.MapStr{
			"resource_type":  record.ResourceType,
			"resource_id":    record.ResourceID,
			"principal_type": record.PrincipalType,
			"principal_id":   record.PrincipalID,
			"permission":     record.Permission,
			"share_id":       record.ID,
		},
	}
	audit.SetID(util.GetUUID())
	audit.SetSystemValue(orm.OwnerIDKey, userID)
	ctx := orm.NewContext()
	ctx.DirectAccess()
	if err := orm.Save(ctx, audit); err != nil {
		log.Errorf("failed to save share audit: %v", err)
	}
}

func (s *SharingService) prepareShareForWrite(ctx *orm.Context, user *security.UserSessionInfo, share *SharingRecord, resolved *ResolvedResource, userID string) error {
	share.ResourceType = resolved.Resource.ResourceType
	share.ResourceID = resolved.Resource.ResourceID
	share.ResourceCategoryType = resolved.Resource.ResourceCategoryType
	share.ResourceCategoryID = resolved.Resource.ResourceCategoryID

	if share.ResourceParentPath == "" {
		share.ResourceParentPath = resolved.Resource.ResourceParentPath
	}
	share.ResourceParentPath = util.NormalizeFolderPath(share.ResourceParentPath)
	if share.ResourceFullPath == "" {
		share.ResourceFullPath = resolved.Resource.ResourceFullPath
	}
	if share.ResourceIsFolder && share.ResourceFullPath != "" {
		share.ResourceFullPath = util.NormalizeFolderPath(share.ResourceFullPath)
	}
	share.ResourceParentPathReversed = util.ReverseString(share.ResourceParentPath)
	share.GrantedBy = userID
	share.ID = buildSharingRecordID(ctx, user, share)
	if share.GetSystemString(orm.OwnerIDKey) == "" {
		share.SetSystemValue(orm.OwnerIDKey, userID)
	}
	return prepareShareForWrite(ctx, user, resolved, share)
}

// CreateOrUpdateShares handles sharing resources with users/groups
func (s *SharingService) CreateOrUpdateShares(ctx *orm.Context, userID string, req *ShareRequest) (*BulkOpResponses[SharingRecord], error) {
	list := NewBulkOpResponses[SharingRecord]()
	sessionUser, err := security.GetUserFromContext(ctx.Context)
	if err != nil || sessionUser == nil {
		return nil, errors.New("invalid user info")
	}
	if userID == "" {
		userID = sessionUser.MustGetUserID()
	}

	//TODO, verify these share records, check the resource paths and the resource are well and correctly aligned
	// Handle revokes
	for _, revoke := range req.Revokes {
		if revoke.ID != "" {
			existingShare, err := s.getShareByID(ctx, revoke.ID)
			if err != nil {
				return nil, errors.Errorf("failed to get share for revoke: %v", err)
			}
			if existingShare == nil {
				return nil, errors.Errorf("failed to revoke share: share was not found")
			}

			resolvedResource, err := s.resolveResource(ctx, existingShare.ResourceEntity)
			if err != nil {
				return nil, errors.Errorf("failed to validate revoke resource: %v", err)
			}
			if err := validateResolvedResource(ctx, sessionUser, resolvedResource); err != nil {
				return nil, err
			}
			if err := s.ensureShareManageAccess(sessionUser, resolvedResource); err != nil {
				return nil, err
			}

			deleteCtx := cloneShareContext(ctx)
			deleteCtx.DirectWriteAccess()
			deleteCtx.PermissionScope(security.PermissionScopePlatform)

			err = orm.Delete(deleteCtx, existingShare)
			if err != nil {
				return nil, errors.Errorf("failed to revoke share: %v", err)
			}
			list.AddDeleted(existingShare)
			emitShareAudit(userID, "share.revoke", existingShare)
		}
	}

	// Create records for each share
	for _, share := range req.Shares {
		resolvedResource, err := s.resolveResource(ctx, share.ResourceEntity)
		if err != nil {
			return list, errors.Errorf("failed to validate resource: %v", err)
		}
		if err := validateResolvedResource(ctx, sessionUser, resolvedResource); err != nil {
			return list, err
		}
		if err := s.validatePrincipal(ctx, sessionUser, share.PrincipalType, share.PrincipalID); err != nil {
			return list, errors.Errorf("failed to validate principal: %v", err)
		}
		if err := s.ensureShareManageAccess(sessionUser, resolvedResource); err != nil {
			return list, err
		}

		if err := s.prepareShareForWrite(ctx, sessionUser, &share, resolvedResource, userID); err != nil {
			return list, errors.Errorf("failed to prepare share: %v", err)
		}

		existingShare, err := s.getShareByID(ctx, share.ID)
		if err != nil {
			return list, errors.Errorf("failed to check existing share: %v", err)
		}

		if existingShare != nil {
			// Check if permission is actually different
			if existingShare.Permission == share.Permission {
				log.Debugf("Share already exists with same permission for principal %s on resource %s", share.PrincipalID, share.ResourceID)
				list.AddUnchanged(existingShare)
				continue // Skip if permission is the same
			}

			// Update existing share with new permission
			err := s.updateExistingShare(ctx, existingShare, share.Permission, userID, sessionUser)
			if err != nil {
				return list, errors.Errorf("failed to update existing share: %v", err)
			}

			list.AddUpdated(existingShare)
			emitShareAudit(userID, "share.update", existingShare)
			log.Debugf("Updated existing share for principal %s on resource %s (permission changed from %v to %v)",
				share.PrincipalID, share.ResourceID, existingShare.Permission, share.Permission)
		} else {
			if err := orm.Create(ctx, &share); err != nil {
				existingShare, lookupErr := s.getShareByID(ctx, share.ID)
				if lookupErr == nil && existingShare != nil && existingShare.Permission == share.Permission {
					list.AddUnchanged(existingShare)
					continue
				}
				return list, errors.Errorf("failed to create share: %v", err)
			}
			list.AddCreated(&share)
			emitShareAudit(userID, "share.grant", &share)
			log.Debugf("Created new share for principal %s on resource %s", share.PrincipalID, share.ResourceID)
		}
	}

	return list, nil
}

// Helper method to get resource path
func (s *SharingService) getResourcePath(ctx *orm.Context, resourceType, resourceID, resourcePath string) string {
	// This is a placeholder - in real implementation, you would fetch the resource
	// from the appropriate data source and extract its path
	// For now, return root as default
	if resourcePath != "" {
		return resourcePath
	}
	return "/"
}

// GetInheritOrCurrentPathSharingRules
func GetSharingRules(user *security.UserSessionInfo, resourceType string, resourceID string, resourceParentPath string, filters []*orm.Clause) ([]SharingRecord, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Size(1000)

	//filter directly shared objects or folder
	clauses := []*orm.Clause{}
	if resourceType != "" {
		clauses = append(clauses, orm.TermQuery("resource_type", resourceType))
	}

	if user != nil {
		boolQ := orm.BooleanQuery()
		boolQ.Parameter("minimum_should_match", 1)
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", user.MustGetUserID()), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

		if len(teamsID) > 0 {
			boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
		}

		//add user's scope filter, either user's id or user's team
		clauses = append(clauses, boolQ)
	}

	if resourceID != "" {
		clauses = append(clauses, orm.TermQuery("resource_id", resourceID))
	}

	if len(clauses) == 0 {
		return shares, errors.New("invalid clauses, should not be empty")
	}

	if resourceParentPath != "" {
		itemsClauses := make([]*orm.Clause, len(clauses))
		copy(itemsClauses, clauses)

		//add more filters
		clauses = append(clauses, orm.TermQuery("resource_is_folder", true))
		clauses = append(clauses, orm.TermsQuery("resource_full_path", util.GetPathAncestors(resourceParentPath)))

		//filter specify items only in this path
		itemsClauses = append(itemsClauses, orm.TermQuery("resource_parent_path", resourceParentPath))
		qb.Should(orm.MustQuery(itemsClauses...))
		qb.MinimumShouldMatch(1)
	}

	//get all possible folder rules, all parent folder with share rules
	qb.Should(orm.MustQuery(clauses...)).MinimumShouldMatch(1)

	qb.Must(filters...)

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithModel(ctx, &SharingRecord{})

	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return shares, err
	}
	return shares, nil
}

// only check for full path, no self path's items
func GetSharingRulesV2(user *security.UserSessionInfo, resourceType string, resourceID string, resourceParentPath string, filters []*orm.Clause) ([]SharingRecord, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Size(1000)

	//filter directly shared objects or folder
	clauses := []*orm.Clause{}
	if resourceType != "" {
		clauses = append(clauses, orm.TermQuery("resource_type", resourceType))
	}

	if user != nil {

		boolQ := orm.BooleanQuery()
		boolQ.Parameter("minimum_should_match", 1)
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", user.MustGetUserID()), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

		if len(teamsID) > 0 {
			boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
		}

		//add user's scope filter, either user's id or user's team
		clauses = append(clauses, boolQ)
	}

	if resourceID != "" {
		clauses = append(clauses, orm.TermQuery("resource_id", resourceID))
	}

	if len(clauses) == 0 {
		return shares, errors.New("invalid clauses, should not be empty")
	}

	//check current resource's parent paths
	if resourceParentPath != "" {
		//add more filters
		clauses = append(clauses, orm.TermQuery("resource_is_folder", true))
		clauses = append(clauses, orm.TermsQuery("resource_full_path", util.GetPathAncestors(resourceParentPath)))
	}

	//get all possible folder rules, all parent folder with share rules
	qb.Must(clauses...)
	qb.Must(filters...)

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithModel(ctx, &SharingRecord{})

	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return shares, err
	}
	return shares, nil
}

func (s *SharingService) GetCategoryObjectFromSharedObjects(user *security.UserSessionInfo, resourceType string) ([]string, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}

	out := []string{}
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Must(orm.TermQuery("resource_category_type", resourceType))

	boolQ := orm.BooleanQuery()
	boolQ.Parameter("minimum_should_match", 1)
	boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", user.MustGetUserID()), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

	if len(teamsID) > 0 {
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
	}

	//add user's scope filter, either user's id or user's team
	qb.Must(boolQ)

	qb.Size(1000)

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithCollapseField(ctx, "resource_category_id")
	orm.WithModel(ctx, &SharingRecord{})

	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return out, err
	}

	if len(shares) > 0 {
		for _, v := range shares {
			out = append(out, v.ResourceCategoryID)
		}
	}

	return out, nil
}

// get flat level resources, no nested path hierarchy
func (s *SharingService) GetResourceIDsByResourceTypeForUser(user *security.UserSessionInfo, resourceType string) ([]string, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}

	userID := user.MustGetUserID()

	out := []string{}
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Must(orm.TermQuery("resource_type", resourceType))

	boolQ := orm.BooleanQuery()
	boolQ.Parameter("minimum_should_match", 1)
	boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", userID), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

	if len(teamsID) > 0 {
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
	}

	//add user's scope filter, either user's id or user's team
	qb.Must(boolQ)

	qb.Size(1000)
	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithCollapseField(ctx, "resource_category_id")
	orm.WithModel(ctx, &SharingRecord{})

	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return out, err
	}

	if len(shares) > 0 {
		for _, v := range shares {
			if v.Permission > None {
				out = append(out, v.ResourceID)
			}
		}
	}

	return out, nil
}

// read+ permit rules
func (s *SharingService) GetDirectResourceRulesByResourceTypeAndUserID(userID string, teamsID []string, resourceType string, resourceID []string, miniPermission SharingPermission) ([]SharingRecord, error) {

	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Must(orm.TermQuery("resource_type", resourceType))
	if len(resourceID) > 0 {
		qb.Must(orm.TermsQuery("resource_id", resourceID))
	}

	boolQ := orm.BooleanQuery()
	boolQ.Parameter("minimum_should_match", 1)
	boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", userID), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

	if len(teamsID) > 0 {
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
	}

	//add user's scope filter, either user's id or user's team
	qb.Must(boolQ)

	if miniPermission > -1 {
		qb.Must(orm.Range("permission").Gte(miniPermission))
	}
	qb.Size(10000)
	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithModel(ctx, &SharingRecord{})

	err, _ := elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return shares, err
	}
	return shares, nil
}

func (s *SharingService) GetDirectResourceRulesByResourceCategoryAndUserID(userID string, teamsID []string, resourceType string, resourceCategoryType string, resourceCategoryID []string, miniPermission SharingPermission) ([]SharingRecord, error) {

	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Must(orm.TermQuery("resource_type", resourceType))
	qb.Must(orm.TermQuery("resource_category_type", resourceCategoryType))
	if len(resourceCategoryID) > 0 {
		qb.Must(orm.TermsQuery("resource_category_id", resourceCategoryID))
	}

	boolQ := orm.BooleanQuery()
	boolQ.Parameter("minimum_should_match", 1)
	boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", userID), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

	if len(teamsID) > 0 {
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
	}

	//add user's scope filter, either user's id or user's team
	qb.Must(boolQ)

	if miniPermission > -1 {
		qb.Must(orm.Range("permission").Gte(miniPermission))
	}
	qb.Size(10000)

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithModel(ctx, &SharingRecord{})

	err, _ := elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return shares, err
	}
	return shares, nil
}

func (s *SharingService) GetCategoryVisibleWithChildrenSharedObjects(user *security.UserSessionInfo, resourceType, resourceID string) (SharingPermission, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return None, err
	}
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Size(1000)
	qb.Must(orm.TermQuery("resource_category_type", resourceType))
	qb.Must(orm.TermQuery("resource_category_id", resourceID))

	boolQ := orm.BooleanQuery()
	boolQ.Parameter("minimum_should_match", 1)
	boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", user.MustGetUserID()), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

	if len(teamsID) > 0 {
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
	}

	//add user's scope filter, either user's id or user's team
	qb.Must(boolQ)

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithCollapseField(ctx, "resource_category_id")
	orm.WithModel(ctx, &SharingRecord{})

	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return None, err
	}

	if len(shares) > 0 {
		return View, err
	}

	return None, nil
}

func (s *SharingService) GetAllCategoryVisibleWithChildrenSharedObjects(userID string, teamsID []string, resourceType string) ([]SharingRecord, error) {
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Size(1000)
	qb.Must(orm.TermQuery("resource_category_type", resourceType))

	boolQ := orm.BooleanQuery()
	boolQ.Parameter("minimum_should_match", 1)
	boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", userID), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

	if len(teamsID) > 0 {
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
	}

	//add user's scope filter, either user's id or user's team
	qb.Must(boolQ)

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithCollapseField(ctx, "resource_category_id")
	orm.WithModel(ctx, &SharingRecord{})

	err, _ := elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return shares, err
	}
	return shares, nil
}

func (s *SharingService) GetResourcePermissions(user *security.UserSessionInfo, resourceType string, resourceIDs []string) ([]SharingRecord, error) {
	teamsID, err := team.TeamIDsForSession(user)
	if err != nil {
		return nil, err
	}
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Size(1000)
	qb.Must(orm.TermQuery("resource_type", resourceType))
	qb.Must(orm.TermsQuery("resource_id", resourceIDs))

	if user != nil {

		boolQ := orm.BooleanQuery()
		boolQ.Parameter("minimum_should_match", 1)
		boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermQuery("principal_id", user.MustGetUserID()), orm.TermQuery("principal_type", security.PrincipalTypeUser)))

		if len(teamsID) > 0 {
			boolQ.ShouldClauses = append(boolQ.ShouldClauses, orm.MustQuery(orm.TermsQuery("principal_id", teamsID), orm.TermQuery("principal_type", security.PrincipalTypeTeam)))
		}

		//add user's scope filter, either user's id or user's team
		qb.Must(boolQ)
	}

	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithModel(ctx, &SharingRecord{})

	err, _ = elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return shares, err
	}

	return shares, nil
}

// checkExistingShare checks if a share already exists for the same resource, principal, and path
func (s *SharingService) checkExistingShare(resourceID, resourceType, principalID, principalType, resourceParentPath string) (*SharingRecord, error) {
	var shares []SharingRecord
	qb := orm.NewQuery()
	qb.Must(orm.TermQuery("resource_id", resourceID))
	qb.Must(orm.TermQuery("resource_type", resourceType))
	qb.Must(orm.TermQuery("principal_id", principalID))
	qb.Must(orm.TermQuery("principal_type", principalType))
	qb.Must(orm.TermQuery("resource_parent_path", resourceParentPath))
	ctx := orm.NewContext()
	ctx.DirectReadAccess()

	ctx.PermissionScope(security.PermissionScopePlatform)

	orm.WithModel(ctx, &SharingRecord{})

	err, _ := elastic.SearchV2WithResultItemMapper(ctx, &shares, qb, nil)
	if err != nil {
		return nil, err
	}

	if len(shares) > 0 {
		return &shares[0], nil
	}

	return nil, nil
}

// updateExistingShare updates an existing share record
func (s *SharingService) updateExistingShare(parent *orm.Context, existingShare *SharingRecord, newPermission SharingPermission, grantedBy string, user *security.UserSessionInfo) error {
	ctx := cloneShareContext(parent)
	ctx.DirectWriteAccess()
	ctx.PermissionScope(security.PermissionScopePlatform)

	existingShare.Permission = newPermission
	existingShare.GrantedBy = grantedBy
	if err := prepareExistingShareUpdate(ctx, user, existingShare); err != nil {
		return err
	}

	return orm.Save(ctx, existingShare)
}

// permissionToString converts SharingPermission to string representation
func permissionToString(perm SharingPermission) string {
	switch perm {
	case None:
		return "None"
	case View:
		return "view"
	case Comment:
		return "comment"
	case Edit:
		return "edit"
	case Share:
		return "share"
	case Owner:
		return "owner"
	default:
		return "unknown"
	}
}
