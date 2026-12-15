package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/zibyn/orrery/internal/httpjson"
	"github.com/zibyn/orrery/internal/supervisor"
)

// OpenAPIDocument is generated from the same route table that serves requests,
// so the document cannot drift from the handlers (ticket #47).
func (s *Server) OpenAPIDocument() map[string]any {
	paths := map[string]any{}
	for _, rt := range s.routes() {
		key := "/api/v1" + rt.Path
		item, _ := paths[key].(map[string]any)
		if item == nil {
			item = map[string]any{}
			paths[key] = item
		}
		op := map[string]any{
			"operationId": rt.OperationID,
			"summary":     rt.Summary,
			"tags":        []string{tagFor(rt.Path)},
			"responses":   responsesFor(rt),
		}
		var params []any
		for _, name := range pathParams(rt.Path) {
			schema := map[string]any{"type": "string", "format": "uuid"}
			if name == "port" {
				schema = map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}
			}
			if name == "name" {
				schema = map[string]any{"type": "string"}
			}
			params = append(params, map[string]any{
				"name": name, "in": "path", "required": true,
				"schema": schema,
			})
		}
		for _, name := range rt.Query {
			schema := map[string]any{"type": "string"}
			if name == "limit" {
				schema = map[string]any{"type": "integer", "minimum": 1, "maximum": maxPageSize}
			}
			params = append(params, map[string]any{
				"name": name, "in": "query", "required": false, "schema": schema,
			})
		}
		if len(params) > 0 {
			op["parameters"] = params
		}
		if rt.Request != "" {
			op["requestBody"] = map[string]any{
				"required": true,
				"content":  map[string]any{requestMediaType(rt): map[string]any{"schema": schemaRef(rt.Request)}},
			}
		}
		item[strings.ToLower(rt.Method)] = op
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "Orrery API",
			"version":     "1.0.0",
			"description": "Generated from the server route table. docs/spec/api.md is the semantic authority.",
		},
		"paths":      paths,
		"components": map[string]any{"schemas": schemas()},
	}
}

// requestMediaType is JSON except for Polaris's Back-Channel Logout, which
// OIDC Back-Channel Logout 1.0 defines as a form post.
func requestMediaType(rt route) string {
	if rt.OperationID == "polarisBackchannelLogout" {
		return "application/x-www-form-urlencoded"
	}
	return "application/json"
}

func schemaRef(name string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func tagFor(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return "root"
	}
	return parts[0]
}

func pathParams(path string) []string {
	var names []string
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(segment, "{"), "}"))
		}
	}
	return names
}

func responsesFor(rt route) map[string]any {
	success := map[string]any{"description": "Success"}
	if rt.Response != "" {
		success["content"] = map[string]any{"application/json": map[string]any{"schema": schemaRef(rt.Response)}}
	}
	responses := map[string]any{strconv.Itoa(rt.SuccessStatus): success}
	if rt.SuccessStatus == http.StatusFound {
		success["description"] = "Redirect"
		success["headers"] = map[string]any{
			"Location": map[string]any{"schema": map[string]any{"type": "string"}},
		}
	}
	if rt.SuccessStatus == http.StatusSwitchingProtocols {
		success["description"] = "Switching Protocols. The WebSocket subprotocol is sandbox.v1."
		if rt.OperationID == "attachExecPTY" {
			success["description"] = "Switching Protocols. The WebSocket subprotocol is sandbox.v1; binary frames carry terminal bytes and text frames carry controls."
		}
		responses["503"] = problemResponse("unavailable")
	}
	for _, status := range []string{"400", "401", "403", "404", "409", "500"} {
		responses[status] = problemResponse(problemCodeFor(status))
	}
	if rt.OperationID == "createSession" {
		responses["429"] = map[string]any{
			"description": httpjson.Title("rate_limited"),
			"headers": map[string]any{
				"Retry-After": map[string]any{"schema": map[string]any{"type": "integer", "description": "Seconds until another attempt is allowed."}},
			},
			"content": map[string]any{"application/problem+json": map[string]any{"schema": schemaRef("Problem")}},
		}
	}
	switch rt.OperationID {
	case "putSecret":
		// PUT upserts: 201 when the Secret is new, 200 when it is overwritten.
		responses["201"] = map[string]any{
			"description": "Created",
			"content":     map[string]any{"application/json": map[string]any{"schema": schemaRef(rt.Response)}},
		}
		responses["413"] = problemResponse("payload_too_large")
		responses["429"] = problemResponse("quota_exceeded")
		responses["503"] = problemResponse("unavailable")
	case "listSecrets", "deleteSecret":
		responses["503"] = problemResponse("unavailable")
	case "createTemplate", "createTemplateVersion":
		// An Idempotency-Key replay returns the resource that already exists.
		responses["200"] = map[string]any{
			"description": "The Template or TemplateVersion created by an earlier request with the same Idempotency-Key",
			"content":     map[string]any{"application/json": map[string]any{"schema": schemaRef(rt.Response)}},
		}
		if rt.OperationID == "createTemplateVersion" {
			// A build is asynchronous; an unfulfillable build ends the version
			// failed/build_failed through admission, not with 422.
			responses["503"] = problemResponse("unavailable")
		}
	case "createVolumeUpload":
		responses["413"] = problemResponse("payload_too_large")
		responses["503"] = problemResponse("unavailable")
	case "createService":
		// An Idempotency-Key replay returns the existing Service.
		responses["200"] = map[string]any{
			"description": "The Service created by an earlier request with the same Idempotency-Key",
			"content":     map[string]any{"application/json": map[string]any{"schema": schemaRef(rt.Response)}},
		}
		responses["422"] = problemResponse("unsupported")
		responses["429"] = problemResponse("quota_exceeded")
	case "createServiceEndpoint", "createSandboxBinding":
		// The natural key makes a repeat return the existing row.
		responses["200"] = map[string]any{
			"description": "The existing Endpoint or Binding; creation is idempotent on its natural key",
			"content":     map[string]any{"application/json": map[string]any{"schema": schemaRef(rt.Response)}},
		}
		responses["422"] = problemResponse("unsupported")
	case "setServiceEndpointReady":
		// Marking an Endpoint ready runs the Service participant capability and
		// placement checks, which can reject the Node with 422.
		responses["422"] = problemResponse("unsupported")
	case "commitVolumeUpload", "getVolumeManifest", "createVolumeDownloads":
		responses["503"] = problemResponse("unavailable")
	}
	return responses
}

func problemResponse(code string) map[string]any {
	return map[string]any{
		"description": httpjson.Title(code),
		"content":     map[string]any{"application/problem+json": map[string]any{"schema": schemaRef("Problem")}},
	}
}

func problemCodeFor(status string) string {
	n, _ := strconv.Atoi(status)
	return httpjson.CodeForStatus(n)
}

func schemas() map[string]any {
	nullableString := map[string]any{"type": []string{"string", "null"}}
	nullableTime := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
	nullableNumber := map[string]any{"type": []string{"number", "null"}}
	nullableInteger := map[string]any{"type": []string{"integer", "null"}}
	return map[string]any{
		"Problem": map[string]any{
			"type":     "object",
			"required": []string{"type", "title", "status", "code"},
			"properties": map[string]any{
				"type":   map[string]any{"type": "string"},
				"title":  map[string]any{"type": "string"},
				"status": map[string]any{"type": "integer"},
				"detail": map[string]any{"type": "string"},
				"code": map[string]any{"type": "string", "enum": []string{
					"invalid_request", "unauthenticated", "permission_denied", "not_found",
					"conflict", "precondition_failed", "payload_too_large", "unsupported",
					"quota_exceeded", "rate_limited", "internal", "unavailable",
				}},
			},
		},
		"Quota": map[string]any{
			"type":     "object",
			"required": []string{"gpus", "sandboxes"},
			"properties": map[string]any{
				"gpus":      map[string]any{"type": "integer", "minimum": 0},
				"sandboxes": map[string]any{"type": "integer", "minimum": 0},
			},
		},
		"User": map[string]any{
			"type":     "object",
			"required": []string{"id", "name", "is_admin", "machine", "quota", "created_at"},
			"properties": map[string]any{
				"id":         map[string]any{"type": "string", "format": "uuid"},
				"name":       map[string]any{"type": "string"},
				"email":      nullableString,
				"is_admin":   map[string]any{"type": "boolean"},
				"machine":    map[string]any{"type": "boolean", "description": "a machine User: no Polaris identity, API Tokens only"},
				"quota":      schemaRef("Quota"),
				"created_at": map[string]any{"type": "string", "format": "date-time"},
				"deleted_at": nullableTime,
			},
		},
		"UserList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("User")},
				"next_cursor": nullableString,
			},
		},
		"UpdateUserRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":  map[string]any{"type": "string"},
				"email": nullableString,
			},
		},
		"SetQuotaRequest": map[string]any{
			"type":     "object",
			"required": []string{"gpus", "sandboxes"},
			"properties": map[string]any{
				"gpus":      map[string]any{"type": "integer", "minimum": 0},
				"sandboxes": map[string]any{"type": "integer", "minimum": 0},
			},
		},
		"QuotaUsageItem": map[string]any{
			"type":     "object",
			"required": []string{"limit", "used"},
			"properties": map[string]any{
				"limit": map[string]any{"type": "integer"},
				"used":  map[string]any{"type": "integer"},
			},
		},
		"UserQuotaUsage": map[string]any{
			"type":     "object",
			"required": []string{"gpus", "sandboxes"},
			"properties": map[string]any{
				"gpus":      schemaRef("QuotaUsageItem"),
				"sandboxes": schemaRef("QuotaUsageItem"),
			},
		},
		"Token": map[string]any{
			"type":     "object",
			"required": []string{"id", "kind", "name", "scope", "created_at"},
			"properties": map[string]any{
				"id":           map[string]any{"type": "string", "format": "uuid"},
				"kind":         map[string]any{"type": "string", "enum": []string{"token", "session"}},
				"name":         map[string]any{"type": "string"},
				"scope":        map[string]any{"type": "string", "enum": []string{"read_only", "user", "admin"}},
				"expires_at":   nullableTime,
				"last_used_at": nullableTime,
				"created_at":   map[string]any{"type": "string", "format": "date-time"},
				"current":      map[string]any{"type": "boolean", "description": "Set in GET /users/me/tokens on the credential making the request."},
			},
		},
		"CreatedToken": map[string]any{
			"allOf": []any{
				schemaRef("Token"),
				map[string]any{
					"type":       "object",
					"required":   []string{"token"},
					"properties": map[string]any{"token": map[string]any{"type": "string", "description": "Plaintext, shown only in this response."}},
				},
			},
		},
		"TokenList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Token")},
				"next_cursor": nullableString,
			},
		},
		"CreateTokenRequest": map[string]any{
			"type":     "object",
			"required": []string{"name", "scope"},
			"properties": map[string]any{
				"name":       map[string]any{"type": "string"},
				"scope":      map[string]any{"type": "string", "enum": []string{"read_only", "user", "admin"}},
				"expires_at": nullableTime,
			},
		},
		"CLILogin": map[string]any{
			"type":     "object",
			"required": []string{"device_code", "user_code", "verification_uri", "expires_in", "interval"},
			"properties": map[string]any{
				"device_code":      map[string]any{"type": "string", "description": "Secret; the CLI polls with it and never shows it."},
				"user_code":        map[string]any{"type": "string", "description": "Eight letters as XXXX-XXXX, shown in the terminal and confirmed in the console."},
				"verification_uri": map[string]any{"type": "string", "description": "The console page that approves the login; append ?code=<user_code>."},
				"expires_in":       map[string]any{"type": "integer", "description": "Seconds until the login expires."},
				"interval":         map[string]any{"type": "integer", "description": "Seconds between polls."},
			},
		},
		"CLILoginApproveRequest": map[string]any{
			"type":       "object",
			"required":   []string{"user_code"},
			"properties": map[string]any{"user_code": map[string]any{"type": "string", "description": "Case, spaces and the dash are ignored."}},
		},
		"CLILoginTokenRequest": map[string]any{
			"type":       "object",
			"required":   []string{"device_code"},
			"properties": map[string]any{"device_code": map[string]any{"type": "string"}},
		},
		"CLILoginToken": map[string]any{
			"type":     "object",
			"required": []string{"status"},
			"properties": map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"pending", "approved"}},
				"token":  map[string]any{"type": "string", "description": "A new user-scoped API Token, present only when approved and returned once."},
			},
		},
		"BackchannelLogoutForm": map[string]any{
			"type":     "object",
			"required": []string{"logout_token"},
			"properties": map[string]any{
				"logout_token": map[string]any{"type": "string", "description": "A Polaris-signed OIDC Back-Channel Logout token."},
			},
		},
		"Secret": map[string]any{
			"type":     "object",
			"required": []string{"name", "updated_at"},
			"properties": map[string]any{
				"name":       map[string]any{"type": "string", "description": "The value is never returned."},
				"updated_at": map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"SecretList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Secret")},
				"next_cursor": nullableString,
			},
		},
		"PutSecretRequest": map[string]any{
			"type":     "object",
			"required": []string{"value"},
			"properties": map[string]any{
				"value": map[string]any{"type": "string", "maxLength": maxSecretBytes,
					"description": "At most 24 KiB of UTF-8 bytes."},
			},
		},
		"PolarisWebhookEvent": map[string]any{
			"type":        "object",
			"description": "A Polaris User event, signed the Standard Webhooks way (webhook-id, webhook-timestamp, webhook-signature) with oidc.webhook_secret. An unknown type or sub, a stale event or a machine User is acknowledged with 204 and ignored.",
			"required":    []string{"type", "timestamp", "data"},
			"properties": map[string]any{
				"type":      map[string]any{"type": "string", "description": "user.disabled, user.enabled, user.deleted or user.updated."},
				"timestamp": map[string]any{"type": "string", "format": "date-time", "description": "When the event happened; older events than the last applied one are ignored."},
				"data": map[string]any{
					"type":     "object",
					"required": []string{"sub"},
					"properties": map[string]any{
						"sub":     map[string]any{"type": "string"},
						"changed": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "For user.updated; roles clears admin."},
					},
				},
			},
		},
		"AuditRecord": map[string]any{
			"type":     "object",
			"required": []string{"id", "at", "action", "target_type", "target_id", "detail"},
			"properties": map[string]any{
				"id":             map[string]any{"type": "integer"},
				"at":             map[string]any{"type": "string", "format": "date-time"},
				"actor_user_id":  nullableString,
				"actor_name":     nullableString,
				"actor_token_id": nullableString,
				"action":         map[string]any{"type": "string"},
				"target_type":    map[string]any{"type": "string"},
				"target_id":      map[string]any{"type": "string"},
				"correlation_id": nullableString,
				"detail":         map[string]any{"type": "object"},
			},
		},
		"AuditList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("AuditRecord")},
				"next_cursor": nullableString,
			},
		},
		"EnrollmentPacket": map[string]any{
			"type":     "object",
			"required": []string{"id", "packet", "expires_at"},
			"properties": map[string]any{
				"id":         map[string]any{"type": "string", "format": "uuid"},
				"packet":     map[string]any{"type": "string", "description": "Plaintext, shown only in this response. Single-use."},
				"expires_at": map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"GPU": map[string]any{
			"type":     "object",
			"required": []string{"uuid", "model"},
			"properties": map[string]any{
				"uuid":  map[string]any{"type": "string"},
				"model": map[string]any{"type": "string"},
			},
		},
		"Node": map[string]any{
			"type":     "object",
			"required": []string{"id", "name", "status", "paused", "gpus", "created_at"},
			"properties": map[string]any{
				"id":             map[string]any{"type": "string", "format": "uuid"},
				"name":           map[string]any{"type": "string"},
				"status":         map[string]any{"type": "string", "enum": []string{"ready", "paused", "unavailable", "outdated", "lost"}},
				"status_reason":  map[string]any{"type": []string{"string", "null"}, "enum": []any{"heartbeat_stale", "runtime_unhealthy", "capability_missing", nil}, "description": "Why the Node is unavailable; null for every other status."},
				"paused":         map[string]any{"type": "boolean"},
				"lost_at":        nullableTime,
				"agent_version":  nullableString,
				"proto_major":    map[string]any{"type": []string{"integer", "null"}},
				"proto_minor":    map[string]any{"type": []string{"integer", "null"}},
				"last_seen_at":   nullableTime,
				"runtime_health": nullableString,
				"capabilities":   map[string]any{"type": []string{"object", "null"}},
				"hardware":       map[string]any{"type": []string{"object", "null"}},
				"gpus":           map[string]any{"type": "array", "items": schemaRef("GPU")},
				"created_at":     map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"NodeList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Node")},
				"next_cursor": nullableString,
			},
		},
		"CapacityGPU": map[string]any{
			"type":     "object",
			"required": []string{"model", "total", "allocated"},
			"properties": map[string]any{
				"model":     map[string]any{"type": "string"},
				"total":     map[string]any{"type": "integer"},
				"allocated": map[string]any{"type": "integer"},
			},
		},
		"CapacityPool": map[string]any{
			"type":     "object",
			"required": []string{"total", "allocated"},
			"properties": map[string]any{
				"total":     map[string]any{"type": "number"},
				"allocated": map[string]any{"type": "number", "description": "Sum of the Allocations in this pool, not utilization."},
			},
		},
		"CapacityPools": map[string]any{
			"type":        "object",
			"description": "CPU cores or memory bytes, split as admission splits them.",
			"required":    []string{"gpu_pool", "general_pool"},
			"properties": map[string]any{
				"gpu_pool":     map[string]any{"description": "What the cards reserve (GPU count x per-card share); null on a Node without GPUs.", "anyOf": []any{schemaRef("CapacityPool"), map[string]any{"type": "null"}}},
				"general_pool": schemaRef("CapacityPool"),
			},
		},
		"CapacityDiskRegion": map[string]any{
			"type":     "object",
			"required": []string{"areas", "total", "free", "available", "limiting"},
			"properties": map[string]any{
				"areas":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"agent_data", "containerd", "containerd_content", "buildkit"}}},
				"total":     map[string]any{"type": "integer", "description": "Filesystem bytes; zero when unavailable."},
				"free":      map[string]any{"type": "integer", "description": "Available bytes; zero when unavailable."},
				"available": map[string]any{"type": "boolean", "description": "Discovery and sampling succeeded."},
				"limiting":  map[string]any{"type": "boolean", "description": "Below watermark or unavailable; blocks new admissions."},
			},
		},
		"CapacityDisk": map[string]any{
			"type":        "object",
			"description": "Observed, not allocated: admission gates on free space against the watermark.",
			"required":    []string{"total", "free", "watermark"},
			"properties": map[string]any{
				"total":     map[string]any{"type": "integer", "description": "Bytes."},
				"free":      map[string]any{"type": "integer", "description": "Bytes."},
				"watermark": map[string]any{"type": "number", "description": "Fraction of total that must stay free."},
				"regions":   map[string]any{"type": "array", "items": schemaRef("CapacityDiskRegion")},
			},
		},
		"CapacityNode": map[string]any{
			"type":     "object",
			"required": []string{"node_id", "name", "status", "gpus", "cpu", "memory", "disk"},
			"properties": map[string]any{
				"node_id": map[string]any{"type": "string", "format": "uuid"},
				"name":    map[string]any{"type": "string"},
				"status":  map[string]any{"type": "string", "enum": []string{"ready", "paused", "unavailable", "outdated", "lost"}},
				"gpus":    map[string]any{"type": "array", "items": schemaRef("CapacityGPU")},
				"cpu":     map[string]any{"description": "Null until the Node reports hardware.", "anyOf": []any{schemaRef("CapacityPools"), map[string]any{"type": "null"}}},
				"memory":  map[string]any{"description": "Null until the Node reports hardware.", "anyOf": []any{schemaRef("CapacityPools"), map[string]any{"type": "null"}}},
				"disk":    map[string]any{"description": "Null until the Node reports hardware.", "anyOf": []any{schemaRef("CapacityDisk"), map[string]any{"type": "null"}}},
			},
		},
		"CapacityList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("CapacityNode")},
				"next_cursor": nullableString,
			},
		},
		"CreateVolumeRequest": map[string]any{
			"type":     "object",
			"required": []string{"name"},
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Unique among the caller's undeleted Volumes; same rules as a Sandbox name."},
			},
		},
		"Volume": map[string]any{
			"type":        "object",
			"description": "A named directory in object storage, bound to no Node and held by at most one Sandbox at a time (read-write) or mounted read-only by many (read-only).",
			"required":    []string{"id", "name", "state", "mode", "head_generation_id", "held_by", "committed_at", "size", "pending_migration", "created_at"},
			"properties": map[string]any{
				"id":                 map[string]any{"type": "string", "format": "uuid"},
				"name":               map[string]any{"type": "string"},
				"state":              map[string]any{"type": "string", "enum": []string{VolumeReady, VolumeDeleted}},
				"mode":               map[string]any{"type": "string", "enum": []string{VolumeModeReadWrite, VolumeModeReadOnly}, "description": "Fixed at creation."},
				"head_generation_id": map[string]any{"type": []string{"string", "null"}, "format": "uuid", "description": "The Generation a new mount pins; null before the first commit."},
				"held_by":            map[string]any{"type": []string{"string", "null"}, "format": "uuid", "description": "The Sandbox holding the Volume, from pending until it stops, fails or finishes deleting."},
				"committed_at":       map[string]any{"type": []string{"string", "null"}, "format": "date-time", "description": "When the head Generation was committed; null before the first commit."},
				"size":               map[string]any{"type": "integer", "description": "Bytes in the head Generation."},
				"pending_migration":  map[string]any{"type": "boolean", "description": "Migrated from a Workspace whose directory is still on its Node: the content appears after a Sandbox mounting the Volume starts there and commits."},
				"created_at":         map[string]any{"type": "string", "format": "date-time"},
				"deleted_at":         nullableTime,
			},
		},
		"VolumeList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Volume")},
				"next_cursor": nullableString,
			},
		},
		"VolumeUploadRequest": map[string]any{
			"type":     "object",
			"required": []string{"entries"},
			"properties": map[string]any{
				"base_generation_id": map[string]any{"type": []string{"string", "null"}, "format": "uuid", "description": "The head the change applies to; a mismatch is 409. Omit for a never-committed Volume."},
				"entries":            map[string]any{"type": "array", "items": schemaRef("ManifestEntry"), "description": "Entries to add or replace. The server fixes mode to 0644 (executable 0755), uid/gid to 0 and mtime to the commit time."},
				"delete":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Paths relative to the Volume root; deleting a directory removes every entry under it."},
			},
		},
		"VolumeCommit": map[string]any{
			"type":     "object",
			"required": []string{"generation_id", "size"},
			"properties": map[string]any{
				"generation_id": map[string]any{"type": "string", "format": "uuid"},
				"size":          map[string]any{"type": "integer", "description": "Bytes in the new head Generation."},
			},
		},
		"VolumeManifest": map[string]any{
			"type":     "object",
			"required": []string{"generation_id", "entries"},
			"properties": map[string]any{
				"generation_id": nullableString,
				"entries":       map[string]any{"type": "array", "items": map[string]any{"type": "object", "description": "A Generation entry: path, type, size, sha256, blocks, target, mode, uid, gid and mtime."}},
			},
		},
		"VolumeDownloadsRequest": map[string]any{
			"type":     "object",
			"required": []string{"sha256"},
			"properties": map[string]any{
				"sha256": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Object digests: a small file's sha256, or one 4 MiB block of a large file."},
			},
		},
		"ServiceEndpoint": map[string]any{
			"type":     "object",
			"required": []string{"sandbox_id", "state", "address", "ready"},
			"properties": map[string]any{
				"sandbox_id": map[string]any{"type": "string", "format": "uuid"},
				"state":      map[string]any{"type": "string", "enum": sandboxStateNames, "description": "The Sandbox's current state."},
				"address":    map[string]any{"type": "string", "description": "The Sandbox's current IPv4 address; empty while it is not running."},
				"ready":      map[string]any{"type": "boolean", "description": "Only a ready Endpoint enters DNS and the Access Edge."},
			},
		},
		"Service": map[string]any{
			"type":        "object",
			"description": "A stable owner-scoped service name and port set; it owns no Sandbox.",
			"required":    []string{"id", "name", "ports", "allowed_consumers", "endpoints"},
			"properties": map[string]any{
				"id":                map[string]any{"type": "string", "format": "uuid"},
				"name":              map[string]any{"type": "string", "description": "An RFC 1123 label, unique among the owner's undeleted Services and fixed at creation."},
				"ports":             map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": minServicePort, "maximum": maxServicePort}, "description": "Non-empty and fixed at creation; the whole authorisation a Binding grants."},
				"allowed_consumers": map[string]any{"type": "array", "items": map[string]any{"type": "string", "format": "uuid"}, "description": "When non-empty, only these same-owner Sandboxes may Bind; empty allows any same-owner Sandbox."},
				"endpoints":         map[string]any{"type": "array", "maxItems": maxServiceEndpoints, "items": schemaRef("ServiceEndpoint")},
			},
		},
		"ServiceList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "maxItems": maxServicesPerOwner, "items": schemaRef("Service")},
				"next_cursor": nullableString,
			},
		},
		"CreateServiceRequest": map[string]any{
			"type":     "object",
			"required": []string{"name", "ports"},
			"properties": map[string]any{
				"name":              map[string]any{"type": "string", "description": fmt.Sprintf("An RFC 1123 label, at most %d characters.", maxServiceNameLen)},
				"ports":             map[string]any{"type": "array", "maxItems": maxServicePorts, "items": map[string]any{"type": "integer", "minimum": minServicePort, "maximum": maxServicePort}},
				"allowed_consumers": map[string]any{"type": "array", "items": map[string]any{"type": "string", "format": "uuid"}, "description": "Optional same-owner Sandbox ids; empty allows any same-owner Sandbox."},
			},
		},
		"CreateServiceEndpointRequest": map[string]any{
			"type":     "object",
			"required": []string{"sandbox_id"},
			"properties": map[string]any{
				"sandbox_id": map[string]any{"type": "string", "format": "uuid", "description": "A same-owner, non-local Sandbox."},
			},
		},
		"UpdateServiceEndpointRequest": map[string]any{
			"type":     "object",
			"required": []string{"ready"},
			"properties": map[string]any{
				"ready": map[string]any{"type": "boolean", "description": "Setting it true requires the Sandbox to be ready, else 409 conflict."},
			},
		},
		"SandboxBinding": map[string]any{
			"type":     "object",
			"required": []string{"sandbox_id", "service_id", "service_name", "ports"},
			"properties": map[string]any{
				"sandbox_id":   map[string]any{"type": "string", "format": "uuid"},
				"service_id":   map[string]any{"type": "string", "format": "uuid"},
				"service_name": map[string]any{"type": "string"},
				"ports":        map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": minServicePort, "maximum": maxServicePort}, "description": "The Service's ports: a Binding stores no ports."},
			},
		},
		"SandboxBindingList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "maxItems": maxSandboxBindings, "items": schemaRef("SandboxBinding")},
				"next_cursor": nullableString,
			},
		},
		"CreateSandboxBindingRequest": map[string]any{
			"type":     "object",
			"required": []string{"service"},
			"properties": map[string]any{
				"service": map[string]any{"type": "string", "format": "uuid", "description": "The same-owner Service to bind. The Service's ports are the whole grant."},
			},
		},
		"SandboxVolume": map[string]any{
			"type":     "object",
			"required": []string{"volume", "path"},
			"properties": map[string]any{
				"volume": map[string]any{"type": "string", "description": "Volume id, or the caller's Volume name in a request; always the id in a response."},
				"path": map[string]any{
					"type":        "string",
					"description": "Absolute and normalized; not /, not under /.orrery, /proc, /sys or /dev, and not containing or under another mount. May be /workspace.",
				},
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"rw", "ro"},
					"readOnly":    true,
					"description": "How the Sandbox mounts the Volume: read-write or read-only. Response only; a create request takes it from the Volume.",
				},
			},
		},
		"Template": map[string]any{
			"type":     "object",
			"required": []string{"id", "name", "description", "default", "default_gpu", "created_at"},
			"properties": map[string]any{
				"id":                 map[string]any{"type": "string", "format": "uuid"},
				"owner_id":           map[string]any{"type": []string{"string", "null"}, "format": "uuid", "description": "Null for a platform Template."},
				"name":               map[string]any{"type": "string"},
				"description":        map[string]any{"type": "string", "description": "May be empty; user Templates set it at creation, platform Templates from configuration."},
				"default":            map[string]any{"type": "boolean", "description": "True only for the platform Template configured as default."},
				"default_gpu":        map[string]any{"type": "boolean", "description": "True only for the platform Template configured as default_gpu."},
				"current_version_id": map[string]any{"type": []string{"string", "null"}, "format": "uuid"},
				"created_at":         map[string]any{"type": "string", "format": "date-time"},
				"deleted_at":         nullableTime,
			},
		},
		"TemplateList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Template")},
				"next_cursor": nullableString,
			},
		},
		"CreateTemplateRequest": map[string]any{
			"type":     "object",
			"required": []string{"name"},
			"properties": map[string]any{
				"name":        map[string]any{"type": "string"},
				"description": map[string]any{"type": "string", "description": "Trimmed; at most 1024 characters; empty means none."},
			},
		},
		"TemplateVersion": map[string]any{
			"type":     "object",
			"required": []string{"id", "template_id", "state", "source", "created_at"},
			"properties": map[string]any{
				"id":               map[string]any{"type": "string", "format": "uuid"},
				"template_id":      map[string]any{"type": "string", "format": "uuid"},
				"digest":           nullableString,
				"state":            map[string]any{"type": "string", "enum": templateVersionStateNames},
				"cause":            nullableString,
				"source":           map[string]any{"type": "string", "enum": []string{"import", "build"}},
				"build_sandbox_id": nullableString,
				"build_exec_id":    nullableString,
				"provenance":       map[string]any{"type": []string{"object", "null"}},
				"request":          schemaRef("CreateTemplateVersionRequest"),
				"created_at":       map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"TemplateVersionList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("TemplateVersion")},
				"next_cursor": nullableString,
			},
		},
		"CreateTemplateVersionRequest": map[string]any{
			"type":        "object",
			"description": "Exactly one of import or build.",
			"properties": map[string]any{
				"import": map[string]any{
					"type":     "object",
					"required": []string{"ref"},
					"properties": map[string]any{
						"ref":         map[string]any{"type": "string", "description": "ref:tag or ref@sha256:…; a tag is resolved to its digest on submit, then the whole index is copied preserving that digest."},
						"auth_secret": map[string]any{"type": "string", "description": "Name of the caller's Secret holding a Docker config.json for the source."},
					},
				},
				"build": schemaRef("BuildRequest"),
			},
		},
		"BuildRequest": map[string]any{
			"type":        "object",
			"description": "Build a Template on a Node. The build runs with system priority, holds an Allocation, does not count toward User Quota, and is bounded by the deployment build CPU/memory/timeout limits.",
			"required":    []string{"dockerfile"},
			"properties": map[string]any{
				"dockerfile": map[string]any{"type": "string", "description": "Dockerfile text. With base, write only the build steps (no FROM); without base, the Dockerfile must contain its own FROM. There is no default build context."},
				"base":       map[string]any{"type": "string", "description": "TemplateVersion id or Template name (own first, then platform), resolved to the Template's current version digest. When set, the build is single-stage, the Dockerfile must not contain any FROM, and the platform prepends FROM base using the injected named context base. Omit to write a complete Dockerfile with its own FROM."},
				"contexts": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"description":          "Named context to Volume (id or name); pinned to the Volume's head Generation at create time and mounted read-only.",
				},
				"secrets": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"description":          "Docker secret id to Secret name. Every RUN --mount=type=secret,id=<id> in the Dockerfile must map to a Secret, and every id must be referenced by the Dockerfile. A build with Secrets runs without the build cache.",
				},
			},
		},
		"SetTemplateCurrentRequest": map[string]any{
			"type":     "object",
			"required": []string{"version"},
			"properties": map[string]any{
				"version": map[string]any{"type": "string", "format": "uuid"},
			},
		},
		"CreateSandboxRequest": map[string]any{
			"type":     "object",
			"required": []string{"cpu", "memory"},
			"properties": map[string]any{
				"name":   map[string]any{"type": "string", "description": "Unique per User; defaults to the Sandbox id."},
				"labels": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"runtime": map[string]any{
					"type":        "string",
					"enum":        []string{"container", "local"},
					"default":     "container",
					"description": "container places on a containerd Node; local places on a Local Runtime Node and accepts no Template.",
				},
				"volumes": map[string]any{
					"type":        "array",
					"maxItems":    maxSandboxVolumes,
					"items":       schemaRef("SandboxVolume"),
					"description": "Volumes mounted read-write, fixed for the Sandbox's life. The Sandbox holds each from pending until it stops, fails or finishes deleting; one another Sandbox holds is a conflict.",
				},
				"template": map[string]any{"type": "string", "description": "TemplateVersion id or Template name (own first, then platform); omit for the deployment default."},
				"secrets": map[string]any{
					"type":                 "object",
					"description":          "Environment variable name to Secret name; injected into every Exec.",
					"additionalProperties": map[string]any{"type": "string"},
				},
				"cpu":    map[string]any{"type": "number", "exclusiveMinimum": 0, "description": "CPU cores."},
				"memory": map[string]any{"type": "integer", "minimum": 1, "description": "Bytes of memory."},
				"disk":   map[string]any{"type": "integer", "format": "int64", "minimum": 0, "description": "Immutable local allocated-block hard ceiling in bytes, shared by writable rootfs and attached Volume data. Omit for sandbox.disk; 0 is unlimited only when the deployment default is unlimited. Requires enforced XFS project quotas and Agent minor >= 9; not a free-space reservation."},
				"gpu": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"count": map[string]any{"type": "integer", "minimum": 0, "description": "Whole GPUs; bounded by the User Quota."},
						"model": map[string]any{"type": "string"},
					},
					"required": []string{"count"},
				},
				"idle_stop": map[string]any{"type": "integer", "minimum": 0, "default": 900, "description": "Seconds; 0 disables idle stop."},
				"egress":    schemaRef("Egress"),
			},
		},
		"Egress": map[string]any{
			"type":        "object",
			"description": "Egress Mode, fixed for the Sandbox's life and narrowing only what the deployment's Egress Rules permit. Omitted means open. A mode other than open is placed only on Nodes where egress_policy is enforced.",
			"required":    []string{"mode"},
			"properties": map[string]any{
				"mode": map[string]any{"type": "string", "enum": []string{"open", "none", "allowlist"}},
				"allow": map[string]any{
					"type":        "array",
					"minItems":    1,
					"maxItems":    maxEgressAllow,
					"items":       map[string]any{"type": "string", "description": "IPv4 CIDR (a bare address is /32) with an optional :port."},
					"description": "Required and non-empty for allowlist; rejected with any other mode.",
				},
			},
		},
		"StartupStage":  map[string]any{"type": "string", "enum": supervisor.DiagnosticStages, "description": "Confirmed startup phase; omitted for legacy or unknown diagnostics."},
		"StartupReason": map[string]any{"type": "string", "enum": supervisor.DiagnosticReasons, "description": "Confirmed safe failure reason, never inferred from application stderr."},
		"Sandbox": map[string]any{
			"type":     "object",
			"required": []string{"id", "name", "labels", "runtime", "egress", "state", "template", "conditions", "cpu", "memory", "disk", "idle_stop", "volumes", "commit_pending", "created_at"},
			"properties": map[string]any{
				"id":       map[string]any{"type": "string", "format": "uuid"},
				"name":     map[string]any{"type": "string"},
				"labels":   map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"runtime":  map[string]any{"type": "string", "enum": []string{"container", "local"}},
				"egress":   schemaRef("Egress"),
				"address":  map[string]any{"type": "string", "description": "Current IPv4 address; changes on every start, empty while not running."},
				"state":    map[string]any{"type": "string", "enum": sandboxStateNames},
				"cause":    nullableString,
				"stage":    schemaRef("StartupStage"),
				"reason":   schemaRef("StartupReason"),
				"node_id":  nullableString,
				"template": map[string]any{"type": "string"},
				"cpu":      map[string]any{"type": "number"},
				"memory":   map[string]any{"type": "integer"},
				"disk":     map[string]any{"type": "integer", "format": "int64", "minimum": 0, "description": "Effective immutable local disk hard ceiling in bytes; 0 is unlimited."},
				"gpu": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"count": map[string]any{"type": "integer"},
						"model": map[string]any{"type": "string"},
					},
					"required": []string{"count"},
				},
				"idle_stop":      map[string]any{"type": "integer"},
				"conditions":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Current conditions: commit_stalled while a commit is being retried (a stop's stays stopping, a running Sandbox stays ready); changes_lost after the Sandbox's Node was declared lost."},
				"volumes":        map[string]any{"type": "array", "items": schemaRef("SandboxVolume")},
				"commit_pending": map[string]any{"type": "boolean", "description": "A POST /sandboxes/{id}/commit has not finished; GET with wait_for=committed waits for false. Cleared by a stop (its commit covers it) and by a lost Node (with changes_lost)."},
				"queue_position": map[string]any{"type": "integer", "description": "1-based position in the admission queue while pending."},
				"blocked_reason": nullableString,
				"created_at":     map[string]any{"type": "string", "format": "date-time"},
			},
		},
		"SandboxList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Sandbox")},
				"next_cursor": nullableString,
			},
		},
		"SandboxUsage": map[string]any{
			"type":        "object",
			"description": "The latest sample attributed to the Sandbox's current Node and generation. Null means unknown, never zero. freshness is fresh (within the Node reachability window), stale (older, but the sample still belongs to this instance), or unavailable (no attributable sample).",
			"required":    []string{"sampled_at", "freshness", "cpu_cores", "memory_bytes", "memory_limit_bytes", "gpus", "disk_bytes", "unavailable"},
			"properties": map[string]any{
				"sampled_at":         nullableTime,
				"freshness":          map[string]any{"type": "string", "enum": []string{"fresh", "stale", "unavailable"}},
				"cpu_cores":          map[string]any{"type": []string{"number", "null"}, "description": "Average cores used over the interval between samples; null on the first sample of a run."},
				"memory_bytes":       nullableInteger,
				"memory_limit_bytes": map[string]any{"type": []string{"integer", "null"}, "description": "The instance's memory ceiling in bytes; null when unlimited or unknown."},
				"gpus": map[string]any{
					"type":  "array",
					"items": schemaRef("SandboxGPUUsage"),
				},
				"disk_bytes":  map[string]any{"type": []string{"integer", "null"}, "description": "Allocated disk bytes from the Sandbox's project quota; null until a later Agent minor reports it."},
				"unavailable": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Measurements with no value this round: cpu, memory, memory_limit, gpu, disk."},
			},
		},
		"SandboxGPUUsage": map[string]any{
			"type":     "object",
			"required": []string{"uuid", "utilization_percent", "memory_used_bytes", "memory_total_bytes"},
			"properties": map[string]any{
				"uuid":                map[string]any{"type": "string", "description": "Platform UUID of a whole card allocated to this Sandbox."},
				"utilization_percent": nullableNumber,
				"memory_used_bytes":   nullableInteger,
				"memory_total_bytes":  nullableInteger,
			},
		},
		"CreateExecRequest": map[string]any{
			"type":     "object",
			"required": []string{"argv"},
			"properties": map[string]any{
				"argv":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "description": "The program and its arguments; no shell."},
				"env":     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"cwd":     map[string]any{"type": "string", "description": "Relative to /workspace."},
				"timeout": map[string]any{"type": "integer", "minimum": 1, "description": "Seconds; omit for no timeout."},
				"stdin":   map[string]any{"type": "string", "description": "Written once, then closed."},
				"pty": map[string]any{
					"type":        "object",
					"description": "Present requests a PTY. The output is not stored; attach at GET /execs/{id}/pty. stdin is ignored.",
					"properties": map[string]any{
						"rows": map[string]any{"type": "integer", "minimum": 0, "maximum": 65535},
						"cols": map[string]any{"type": "integer", "minimum": 0, "maximum": 65535},
					},
				},
				"secrets": map[string]any{
					"type":                 "object",
					"description":          "Environment variable name to the Sandbox owner's Secret name, resolved now; overrides the Sandbox's secrets of the same name. Not stored in env or stdin.",
					"additionalProperties": map[string]any{"type": "string"},
				},
			},
		},
		"ExecResult": map[string]any{
			"type":     "object",
			"required": []string{"cause"},
			"properties": map[string]any{
				"cause":     map[string]any{"type": "string", "enum": execCauseNames},
				"stage":     schemaRef("StartupStage"),
				"reason":    schemaRef("StartupReason"),
				"exit_code": map[string]any{"type": "integer"},
				"signal":    map[string]any{"type": "integer"},
			},
		},
		"Exec": map[string]any{
			"type":     "object",
			"required": []string{"id", "sandbox_id", "argv", "state", "log_truncated", "accepted_at"},
			"properties": map[string]any{
				"id":            map[string]any{"type": "string", "format": "uuid"},
				"sandbox_id":    map[string]any{"type": "string", "format": "uuid"},
				"argv":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"cwd":           map[string]any{"type": "string"},
				"timeout":       map[string]any{"type": []string{"integer", "null"}},
				"state":         map[string]any{"type": "string", "enum": []string{"pending", "running", "canceling", "finished"}},
				"result":        map[string]any{"anyOf": []any{schemaRef("ExecResult"), map[string]any{"type": "null"}}},
				"log_truncated": map[string]any{"type": "boolean"},
				"accepted_at":   map[string]any{"type": "string", "format": "date-time"},
				"started_at":    nullableTime,
				"finished_at":   nullableTime,
				"deadline_at":   nullableTime,
			},
		},
		"ExecList": map[string]any{
			"type":     "object",
			"required": []string{"items", "next_cursor"},
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": schemaRef("Exec")},
				"next_cursor": nullableString,
			},
		},
		"ExecOutputFrame": map[string]any{
			"type":     "object",
			"required": []string{"seq", "stream", "data"},
			"properties": map[string]any{
				"seq":      map[string]any{"type": "integer", "description": "The frame's byte offset in the Node record; pass the end of the last frame as after."},
				"stream":   map[string]any{"type": "string", "enum": []string{"stdout", "stderr", "truncated"}},
				"data":     map[string]any{"type": "string"},
				"encoding": map[string]any{"type": "string", "enum": []string{"base64"}, "description": "Present when data is not valid UTF-8."},
			},
		},
		"ExecOutput": map[string]any{
			"type":        "array",
			"items":       schemaRef("ExecOutputFrame"),
			"description": "A page of frames. With follow=true the same frames arrive as WebSocket text messages, ending with a {type: \"result\"} frame.",
		},
		"FileEntry": map[string]any{
			"type":     "object",
			"required": []string{"path", "name", "type", "size", "mode", "mod_time"},
			"properties": map[string]any{
				"path":        map[string]any{"type": "string", "description": "Relative to /workspace."},
				"name":        map[string]any{"type": "string"},
				"type":        map[string]any{"type": "string", "enum": []string{"file", "dir", "symlink", "other"}},
				"size":        map[string]any{"type": "integer"},
				"mode":        map[string]any{"type": "integer", "description": "Permission bits."},
				"mod_time":    map[string]any{"type": "string", "format": "date-time"},
				"link_target": map[string]any{"type": "string", "description": "Present for a symlink."},
			},
		},
		"FileList": map[string]any{
			"type":     "object",
			"required": []string{"items"},
			"properties": map[string]any{
				"items": map[string]any{"type": "array", "items": schemaRef("FileEntry")},
			},
		},
		"FileMkdirRequest": map[string]any{
			"type":     "object",
			"required": []string{"path"},
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
		},
		"FileMoveRequest": map[string]any{
			"type":     "object",
			"required": []string{"from", "to"},
			"properties": map[string]any{
				"from": map[string]any{"type": "string"},
				"to":   map[string]any{"type": "string"},
			},
		},
		"PortTicket": map[string]any{
			"type":     "object",
			"required": []string{"url"},
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "Signed URL on the port's subdomain; valid for 60 seconds."},
			},
		},
		"ManifestEntry": map[string]any{
			"type":     "object",
			"required": []string{"path", "type"},
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "Slash-separated relative path; the parent must be an explicit dir entry."},
				"type":       map[string]any{"type": "string", "enum": []string{"file", "dir", "symlink"}},
				"size":       map[string]any{"type": "integer", "minimum": 0, "maximum": 1 << 40, "description": "File only; required for files, at most 1 TiB."},
				"sha256":     map[string]any{"type": "string", "description": "File only; 64 lowercase hex characters. Required for a file of at most 4 MiB; for a larger file the server computes it from blocks."},
				"blocks":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "File over 4 MiB only: the sha256 of each 4 MiB block in order; the last may be shorter."},
				"executable": map[string]any{"type": "boolean", "description": "File only; the sole recorded permission bit (644 or 755)."},
				"target":     map[string]any{"type": "string", "description": "Symlink only; recorded, never followed."},
			},
		},
		"Upload": map[string]any{
			"type":     "object",
			"required": []string{"upload_id", "expires_at", "puts"},
			"properties": map[string]any{
				"upload_id":  map[string]any{"type": "string", "format": "uuid"},
				"expires_at": map[string]any{"type": "string", "format": "date-time"},
				"puts":       map[string]any{"type": "array", "items": schemaRef("UploadPut")},
			},
		},
		"UploadPut": map[string]any{
			"type":     "object",
			"required": []string{"sha256", "url"},
			"properties": map[string]any{
				"sha256": map[string]any{"type": "string"},
				"url":    map[string]any{"type": "string", "description": "Presigned PUT; send x-amz-checksum-sha256 (base64) with the bytes."},
			},
		},
		"VolumeDownloads": map[string]any{
			"type":     "object",
			"required": []string{"urls"},
			"properties": map[string]any{
				"urls": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Presigned GETs in request order."},
			},
		},
	}
}
