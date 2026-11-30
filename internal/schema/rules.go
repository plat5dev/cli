package schema

import (
	"fmt"
	"sort"
	"strings"
)

// checkStaticRules validates offline semantic rules that JSON Schema alone
// cannot express cleanly, keeping `plat5 validate` aligned with control-plane
// static validation (e.g. scope-specific route restrictions and cross-key
// references to declared kinds, roles, and rate limits).
func checkStaticRules(instance any) []FieldError {
	cfg, ok := instance.(map[string]any)
	if !ok {
		return nil
	}

	kinds, _ := cfg["kinds"].(map[string]any)
	roles, _ := cfg["roles"].(map[string]any)
	rateLimits, _ := cfg["rate_limits"].(map[string]any)

	var errs []FieldError
	add := func(path, msg string) {
		errs = append(errs, FieldError{Path: path, Message: msg})
	}

	// External authorizer rules:
	// - Full external (authorizer without roles): kinds.<k>.bind_creator is forbidden.
	// - Hybrid (authorizer with roles): roles_property cannot start with reserved subject properties.
	if authzRaw, ok := cfg["authorizer"]; ok && authzRaw != nil {
		if len(roles) == 0 {
			for kName, kRaw := range kinds {
				if km, ok := kRaw.(map[string]any); ok {
					if _, has := km["bind_creator"]; has {
						add(fmt.Sprintf("kinds.%s.bind_creator", kName), "cannot be set when authorizer is configured without roles")
					}
				}
			}
		} else if authzMap, ok := authzRaw.(map[string]any); ok {
			if prop, ok := authzMap["roles_property"].(string); ok && prop != "" {
				first := strings.SplitN(prop, ".", 2)[0]
				if first == "root_id" || first == "member_type" {
					add("authorizer.roles_property", fmt.Sprintf("cannot start with reserved subject property %q", first))
				}
			}
		}
	}

	// Roles: bindable_at must reference declared kinds; includes must reference declared roles.
	for roleName, roleRaw := range roles {
		role, ok := roleRaw.(map[string]any)
		if !ok {
			continue
		}
		if ba, ok := role["bindable_at"].([]any); ok {
			for i, kRaw := range ba {
				kName, _ := kRaw.(string)
				if _, exists := kinds[kName]; !exists {
					add(fmt.Sprintf("roles.%s.bindable_at[%d]", roleName, i), fmt.Sprintf("%q is not a kind", kName))
				}
			}
		}
		if inc, ok := role["includes"].([]any); ok {
			for i, rRaw := range inc {
				rName, _ := rRaw.(string)
				if _, exists := roles[rName]; !exists {
					add(fmt.Sprintf("roles.%s.includes[%d]", roleName, i), fmt.Sprintf("%q is not a role", rName))
				}
			}
		}
	}

	// creator_role must reference a declared role when set.
	if cr, ok := cfg["creator_role"].(string); ok && cr != "" {
		if _, exists := roles[cr]; !exists {
			add("creator_role", fmt.Sprintf("%q is not a role", cr))
		}
	}

	// custom_roles.permissions: bindable_at must reference declared kinds.
	if cr, ok := cfg["custom_roles"].(map[string]any); ok {
		if perms, ok := cr["permissions"].(map[string]any); ok {
			for permName, permRaw := range perms {
				perm, ok := permRaw.(map[string]any)
				if !ok {
					continue
				}
				if ba, ok := perm["bindable_at"].([]any); ok {
					for i, kRaw := range ba {
						kName, _ := kRaw.(string)
						if _, exists := kinds[kName]; !exists {
							add(fmt.Sprintf("custom_roles.permissions.%s.bindable_at[%d]", permName, i), fmt.Sprintf("%q is not a kind", kName))
						}
					}
				}
			}
		}
	}

	// rate_limits: count_at must reference a declared kind.
	for rlName, rlRaw := range rateLimits {
		rl, ok := rlRaw.(map[string]any)
		if !ok {
			continue
		}
		if ca, ok := rl["count_at"].(string); ok && ca != "" {
			if _, exists := kinds[ca]; !exists {
				add(fmt.Sprintf("rate_limits.%s.count_at", rlName), fmt.Sprintf("%q is not a kind", ca))
			}
		}
	}

	// defaults.rate_limit: each entry (string or list) must reference a declared policy without count_at.
	if defs, ok := cfg["defaults"].(map[string]any); ok {
		checkDefaultPolicy := func(path, name string) {
			rlRaw, exists := rateLimits[name]
			if !exists {
				add(path, fmt.Sprintf("%q is not a rate_limit policy", name))
				return
			}
			if rl, ok := rlRaw.(map[string]any); ok {
				if ca, ok := rl["count_at"].(string); ok && ca != "" {
					add(path, fmt.Sprintf("%q counts at a kind: a default applies to user and public routes too, which have no node to count at", name))
				}
			}
		}
		switch drl := defs["rate_limit"].(type) {
		case string:
			checkDefaultPolicy("defaults.rate_limit", drl)
		case []any:
			for i, nameRaw := range drl {
				name, _ := nameRaw.(string)
				checkDefaultPolicy(fmt.Sprintf("defaults.rate_limit[%d]", i), name)
			}
		}
	}

	// Services & scopes: static route/scope restrictions + cross-service route collision checks.
	services, _ := cfg["services"].(map[string]any)
	chainPaths := kindChainPaths(kinds)
	seenRoutes := map[string]string{} // "<METHOD> <pathShape>" -> "<service> (<scope>)"

	svcNames := make([]string, 0, len(services))
	for svcName := range services {
		svcNames = append(svcNames, svcName)
	}
	sort.Strings(svcNames)

	for _, svcName := range svcNames {
		svcRaw := services[svcName]
		svc, ok := svcRaw.(map[string]any)
		if !ok {
			continue
		}
		scopes, _ := svc["scopes"].(map[string]any)
		scopeNames := make([]string, 0, len(scopes))
		for scopeName := range scopes {
			scopeNames = append(scopeNames, scopeName)
		}
		sort.Strings(scopeNames)

		for _, scopeName := range scopeNames {
			scopeRaw := scopes[scopeName]
			scopeAt := fmt.Sprintf("services.%s.scopes.%s", svcName, scopeName)
			_, isKind := kinds[scopeName]
			isPublic := scopeName == "public"
			isUser := scopeName == "user"
			if !isKind && !isPublic && !isUser {
				add(scopeAt, fmt.Sprintf("%q is not a kind, user or public", scopeName))
				continue
			}
			scope, ok := scopeRaw.(map[string]any)
			if !ok {
				continue
			}
			routes, _ := scope["routes"].([]any)
			for i, routeRaw := range routes {
				route, ok := routeRaw.(map[string]any)
				if !ok {
					continue
				}
				routeAt := fmt.Sprintf("%s.routes[%d]", scopeAt, i)
				_, routeHasPerms := route["permissions"]
				_, routeHasAudit := route["audit"]
				_, routeHasAllowDeleted := route["allow_deleted"]
				_, routeHasResource := route["resource"]

				if isPublic {
					if routeHasAudit {
						add(routeAt+".audit", "a public route has no audit log")
					}
					if routeHasPerms {
						add(routeAt+".permissions", "a public route takes no permissions")
					}
					if routeHasAllowDeleted {
						add(routeAt+".allow_deleted", "only in a kind scope; this is public")
					}
					if routeHasResource {
						add(routeAt+".resource", "only in a kind scope; this is public")
					}
				}
				if isUser {
					if routeHasPerms {
						add(routeAt+".permissions", "a user route takes no permissions")
					}
					if routeHasAllowDeleted {
						add(routeAt+".allow_deleted", "only in a kind scope; this is user")
					}
					if routeHasResource {
						add(routeAt+".resource", "only in a kind scope; this is user")
					}
				}

				rpath, _ := route["path"].(string)
				var verbs []string

				switch methods := route["methods"].(type) {
				case []any:
					if isKind && !routeHasPerms {
						add(routeAt+".permissions", fmt.Sprintf("required in a %s scope: a permission, list of permissions, or any_member", scopeName))
					}
					for _, v := range methods {
						if verb, ok := v.(string); ok && verb != "" {
							verbs = append(verbs, strings.ToUpper(verb))
						}
					}
				case map[string]any:
					mVerbs := make([]string, 0, len(methods))
					for verb := range methods {
						mVerbs = append(mVerbs, verb)
					}
					sort.Strings(mVerbs)
					for _, verb := range mVerbs {
						mRaw := methods[verb]
						m, _ := mRaw.(map[string]any)
						_, mHasPerms := m["permissions"]
						_, mHasAudit := m["audit"]
						_, mHasResource := m["resource"]
						verbAt := fmt.Sprintf("%s.methods.%s", routeAt, verb)

						if isPublic {
							if mHasAudit {
								add(verbAt+".audit", "a public route has no audit log")
							}
							if mHasPerms {
								add(verbAt+".permissions", "a public route takes no permissions")
							}
							if mHasResource {
								add(verbAt+".resource", "only in a kind scope; this is public")
							}
						}
						if isUser {
							if mHasPerms {
								add(verbAt+".permissions", "a user route takes no permissions")
							}
							if mHasResource {
								add(verbAt+".resource", "only in a kind scope; this is user")
							}
						}
						if isKind && !routeHasPerms && !mHasPerms {
							add(verbAt+".permissions", fmt.Sprintf("required for %s in a %s scope: a permission, list of permissions, or any_member", verb, scopeName))
						}
						if verb != "" {
							verbs = append(verbs, strings.ToUpper(verb))
						}
					}
				}

				if rpath != "" {
					pub := expandScopePublicPath(chainPaths, scopeName, rpath)
					shape := normalizeRouteShape(pub)
					owner := fmt.Sprintf("services.%s.scopes.%s", svcName, scopeName)
					for _, verb := range verbs {
						key := verb + " " + shape
						if prev, dup := seenRoutes[key]; dup {
							add(routeAt, fmt.Sprintf("route %s %s collides with %s", verb, pub, prev))
						} else {
							seenRoutes[key] = owner
						}
					}
				}
			}
		}
	}

	sort.SliceStable(errs, func(i, j int) bool { return errs[i].Path < errs[j].Path })
	return errs
}

func kindChainPaths(kinds map[string]any) map[string]string {
	paths := make(map[string]string, len(kinds))
	for name := range kinds {
		var pieces []string
		cur := name
		seen := map[string]bool{}
		for cur != "" && !seen[cur] {
			seen[cur] = true
			km, ok := kinds[cur].(map[string]any)
			if !ok {
				break
			}
			if p, ok := km["path"].(string); ok && p != "" {
				pieces = append(pieces, p)
			}
			parent, _ := km["parent"].(string)
			cur = parent
		}
		for i, j := 0, len(pieces)-1; i < j; i, j = i+1, j-1 {
			pieces[i], pieces[j] = pieces[j], pieces[i]
		}
		paths[name] = strings.Join(pieces, "")
	}
	return paths
}

func expandScopePublicPath(chainPaths map[string]string, scope, routePath string) string {
	if scope == "user" || scope == "public" {
		return routePath
	}
	base := chainPaths[scope]
	if routePath == "/" {
		return base
	}
	return base + routePath
}

func normalizeRouteShape(p string) string {
	parts := strings.Split(strings.TrimSuffix(p, "/"), "/")
	for i, seg := range parts {
		if len(seg) >= 2 && seg[0] == '{' && seg[len(seg)-1] == '}' {
			parts[i] = "{*}"
		}
	}
	if len(parts) == 1 && parts[0] == "" {
		return "/"
	}
	return strings.Join(parts, "/")
}
