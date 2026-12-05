package hcloud

import (
	"context"
	"fmt"
	"net/url"

	"github.com/hetznercloud/hcloud-go/v2/hcloud/exp/ctxutil"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
)

// InferenceTokenType represents an Inference Token Type in the Hetzner API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types
type InferenceTokenType struct {
	ID          int64
	Name        string
	Kind        InferenceTokenKind
	Description string
	Available   bool
	Prices      *InferenceTokenTypePrices
	DeprecatableResource
}

// InferenceTokenTypePrices represents the prices of an [InferenceTokenType].
type InferenceTokenTypePrices struct {
	Hourly  Price
	Monthly Price
}

// InferenceTokenTypeClient is a client for the Inference Token Type API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
type InferenceTokenTypeClient struct {
	client *Client
}

// GetByID retrieves an [InferenceTokenType] by its ID. If the [InferenceTokenType] does not exist, nil is returned.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types/get_inference_token_type
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenTypeClient) GetByID(ctx context.Context, id int64) (*InferenceTokenType, *Response, error) {
	const opPath = "/inference_token_types/%d"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, id)

	respBody, resp, err := getRequest[schema.InferenceTokenTypeGetResponse](ctx, c.client, reqPath)
	if err != nil {
		if IsError(err, ErrorCodeNotFound) {
			return nil, resp, nil
		}
		return nil, resp, err
	}

	return InferenceTokenTypeFromSchema(respBody.InferenceTokenType), resp, nil
}

// GetByName retrieves an [InferenceTokenType] by its name. If the [InferenceTokenType] does not exist, nil is returned.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types/list_inference_token_types
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenTypeClient) GetByName(ctx context.Context, name string) (*InferenceTokenType, *Response, error) {
	return firstByName(name, func() ([]*InferenceTokenType, *Response, error) {
		return c.List(ctx, InferenceTokenTypeListOpts{Name: name})
	})
}

// Get retrieves an [InferenceTokenType] either by its ID or by its name, depending on whether
// the input can be parsed as an integer. If no matching [InferenceTokenType] is found, it returns nil.
//
// When fetching by ID, see [InferenceTokenTypeClient.GetByID].
// When fetching by name, see [InferenceTokenTypeClient.GetByName].
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenTypeClient) Get(ctx context.Context, idOrName string) (*InferenceTokenType, *Response, error) {
	return getByIDOrName(ctx, c.GetByID, c.GetByName, idOrName)
}

// InferenceTokenTypeListOpts specifies options for listing [InferenceTokenType].
type InferenceTokenTypeListOpts struct {
	ListOpts
	Name string
}

func (l InferenceTokenTypeListOpts) Values() url.Values {
	vals := l.ListOpts.Values()
	if l.Name != "" {
		vals.Add("name", l.Name)
	}
	return vals
}

// List returns a paginated list of [InferenceTokenType] with the given options.
//
// Please note that filters specified in opts are not taken into account
// when their value corresponds to their zero value or when they are empty.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types/list_inference_token_types
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenTypeClient) List(ctx context.Context, opts InferenceTokenTypeListOpts) ([]*InferenceTokenType, *Response, error) {
	const opPath = "/inference_token_types?%s"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, opts.Values().Encode())

	respBody, resp, err := getRequest[schema.InferenceTokenTypeListResponse](ctx, c.client, reqPath)
	if err != nil {
		return nil, resp, err
	}

	return allFromSchemaFunc(respBody.InferenceTokenTypes, InferenceTokenTypeFromSchema), resp, nil
}

// AllWithOpts returns all [InferenceTokenType] with the given options.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types/list_inference_token_types
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenTypeClient) AllWithOpts(ctx context.Context, opts InferenceTokenTypeListOpts) ([]*InferenceTokenType, error) {
	if opts.ListOpts.PerPage == 0 {
		opts.ListOpts.PerPage = 50
	}
	return iterPages(func(page int) ([]*InferenceTokenType, *Response, error) {
		opts.Page = page
		return c.List(ctx, opts)
	})
}

// All returns all [InferenceTokenType].
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-token-types/list_inference_token_types
//
// Experimental: [InferenceTokenTypeClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenTypeClient) All(ctx context.Context) ([]*InferenceTokenType, error) {
	return c.AllWithOpts(ctx, InferenceTokenTypeListOpts{})
}
