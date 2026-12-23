package mcp

import "strings"

// allowedClientIDs builds the list of OIDC clients whose access tokens this
// server accepts. Default is the server's own client; a non-empty
// OIDC_ALLOWED_CLIENT_IDS (comma separated) replaces that default.
func allowedClientIDs(ownClientID, configured string) map[string]struct{} {
	allowed := map[string]struct{}{}
	for _, id := range strings.Split(configured, ",") {
		if id = strings.TrimSpace(id); id != "" {
			allowed[id] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		if id := strings.TrimSpace(ownClientID); id != "" {
			allowed[id] = struct{}{}
		}
	}
	return allowed
}

// looksLikeNonAccessToken reports tokens that are recognisably a refresh
// token or an authorization code, so they are refused without asking the issuer.
func looksLikeNonAccessToken(token string) bool {
	for _, prefix := range []string{"authelia_rt_", "authelia_ac_"} {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}
	return false
}

// checkIntrospection decides on an RFC 7662 introspection answer: the token
// must be active and issued to one of the allowed clients. A missing
// client_id is a denial. The returned reason is for the log only.
func checkIntrospection(data map[string]any, allowed map[string]struct{}) (bool, string) {
	if active, ok := data["active"].(bool); !ok || !active {
		return false, "token not active"
	}
	clientID, ok := data["client_id"].(string)
	if !ok || clientID == "" {
		return false, "no client_id in introspection response"
	}
	if _, ok := allowed[clientID]; !ok {
		return false, "foreign client '" + clientID + "'"
	}
	if use, ok := data["token_use"].(string); ok && use != "" && use != "access_token" {
		return false, "token_use '" + use + "'"
	}
	return true, ""
}
