package client

import (
	"context"
	"net/http"
	"net/url"
)

// Services, Endpoints and Sandbox Bindings (api.md §3). A Service is the
// recommended way to connect a Sandbox to a dependency.

// CreateService creates a Service and returns it with an empty Endpoint list.
func (c *Client) CreateService(ctx context.Context, req CreateServiceRequest, idempotencyKey string) (*Service, error) {
	return clientDo[Service](c, ctx, http.MethodPost, "/api/v1/services", nil, req, idempotencyKey)
}

// ListServices returns one page of the caller's Services.
func (c *Client) ListServices(ctx context.Context, limit int, cursor string) (*ServiceList, error) {
	return clientDo[ServiceList](c, ctx, http.MethodGet, "/api/v1/services", pageQuery(limit, cursor), nil, "")
}

// GetService returns one Service with its Endpoints.
func (c *Client) GetService(ctx context.Context, id string) (*Service, error) {
	return clientDo[Service](c, ctx, http.MethodGet, "/api/v1/services/"+url.PathEscape(id), nil, nil, "")
}

// DeleteService deletes a Service and cascade-removes its Endpoints and
// Bindings; the Sandboxes themselves stay.
func (c *Client) DeleteService(ctx context.Context, id string) (*Service, error) {
	return clientDo[Service](c, ctx, http.MethodDelete, "/api/v1/services/"+url.PathEscape(id), nil, nil, "")
}

// AddServiceEndpoint joins a same-owner Sandbox to a Service. The Endpoint
// starts not ready; the natural key makes a repeat idempotent.
func (c *Client) AddServiceEndpoint(ctx context.Context, serviceID, sandboxID string) (*Service, error) {
	return clientDo[Service](c, ctx, http.MethodPost,
		"/api/v1/services/"+url.PathEscape(serviceID)+"/endpoints", nil,
		map[string]string{"sandbox_id": sandboxID}, "")
}

// SetServiceEndpointReady sets an Endpoint's ready flag. Setting it true
// requires the Sandbox itself to be ready, else the API answers 409.
func (c *Client) SetServiceEndpointReady(ctx context.Context, serviceID, sandboxID string, ready bool) (*Service, error) {
	return clientDo[Service](c, ctx, http.MethodPatch,
		"/api/v1/services/"+url.PathEscape(serviceID)+"/endpoints/"+url.PathEscape(sandboxID), nil,
		map[string]bool{"ready": ready}, "")
}

// RemoveServiceEndpoint removes a Sandbox from a Service.
func (c *Client) RemoveServiceEndpoint(ctx context.Context, serviceID, sandboxID string) (*Service, error) {
	return clientDo[Service](c, ctx, http.MethodDelete,
		"/api/v1/services/"+url.PathEscape(serviceID)+"/endpoints/"+url.PathEscape(sandboxID), nil, nil, "")
}

// CreateSandboxBinding lets a consumer Sandbox use a Service. A repeat is
// idempotent and returns the existing Binding.
func (c *Client) CreateSandboxBinding(ctx context.Context, sandboxID, serviceID string) (*SandboxBinding, error) {
	return clientDo[SandboxBinding](c, ctx, http.MethodPost,
		"/api/v1/sandboxes/"+url.PathEscape(sandboxID)+"/bindings", nil,
		map[string]string{"service": serviceID}, "")
}

// ListSandboxBindings returns one page of a Sandbox's Bindings.
func (c *Client) ListSandboxBindings(ctx context.Context, sandboxID string, limit int, cursor string) (*SandboxBindingList, error) {
	return clientDo[SandboxBindingList](c, ctx, http.MethodGet,
		"/api/v1/sandboxes/"+url.PathEscape(sandboxID)+"/bindings", pageQuery(limit, cursor), nil, "")
}

// DeleteSandboxBinding removes a Sandbox's Binding to a Service.
func (c *Client) DeleteSandboxBinding(ctx context.Context, sandboxID, serviceID string) (*SandboxBinding, error) {
	return clientDo[SandboxBinding](c, ctx, http.MethodDelete,
		"/api/v1/sandboxes/"+url.PathEscape(sandboxID)+"/bindings/"+url.PathEscape(serviceID), nil, nil, "")
}
