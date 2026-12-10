package hcloud

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud/exp/ctxutil"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
)

// InferenceToken represents an Inference Token in the Hetzner API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens
type InferenceToken struct {
	ID                 int64
	Name               string
	InferenceTokenType *InferenceTokenType
	KeyPrefix          string
	Labels             map[string]string
	CostCap            *Price
	Usage              Price
	Created            time.Time
}

// InferenceTokenModel represents an Inference Token Model for an [InferenceToken] in the Hetzner API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_token_models
type InferenceTokenModel struct {
	InferenceToken *InferenceToken
	ID             int64
	Name           string
	Description    string
	Category       string
	Tasks          []string
	RequestLimit   int
	ContextSize    *int64
	ParameterSize  *string
	Quantization   *string
	Icon           *string
	Usages         InferenceTokenModelUsages
	DeprecatableResource
}

// InferenceTokenKind represents the billing kind of an [InferenceToken].
type InferenceTokenKind string

const (
	// InferenceTokenKindUsageBased is the billing kind when an [InferenceToken]
	// is billed per use. A cost cap applies.
	InferenceTokenKindUsageBased InferenceTokenKind = "usage_based"

	// InferenceTokenKindSubscription is the billing kind when an [InferenceToken]
	// is billed for every hour it exists. No cost cap applies.
	InferenceTokenKindSubscription InferenceTokenKind = "subscription"
)

// InferenceTokenModelUsages represents the batched and unbatched usage of the [InferenceTokenModel] for an [InferenceToken].
type InferenceTokenModelUsages struct {
	Batched   InferenceTokenModelUsageBatched
	Unbatched InferenceTokenModelUsageUnbatched
}

// InferenceTokenModelUsageBatched represents the batched usage of the [InferenceTokenModel] for an [InferenceToken].
type InferenceTokenModelUsageBatched struct {
	Cached *InferenceTokenModelUsage
	Hours  *InferenceTokenModelUsage
	Input  *InferenceTokenModelUsage
	Output *InferenceTokenModelUsage
}

// InferenceTokenModelUsageUnbatched represents the unbatched usage of the [InferenceTokenModel] for an [InferenceToken].
type InferenceTokenModelUsageUnbatched struct {
	Cached *InferenceTokenModelUsage
	Hours  *InferenceTokenModelUsage
	Input  *InferenceTokenModelUsage
	Output *InferenceTokenModelUsage
}

// InferenceTokenModelUsage represents the specific usage of an [InferenceTokenModel] for an [InferenceToken].
type InferenceTokenModelUsage struct {
	Amount string
	Usage  Price
}

// InferenceTokenClient is a client for the Inference Token API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
type InferenceTokenClient struct {
	client *Client
}

// GetByID retrieves an [InferenceToken] by its ID. If the [InferenceToken] does not exist, nil is returned.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/get_inference_token
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) GetByID(ctx context.Context, id int64) (*InferenceToken, *Response, error) {
	const opPath = "/inference_tokens/%d"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, id)

	respBody, resp, err := getRequest[schema.InferenceTokenGetResponse](ctx, c.client, reqPath)
	if err != nil {
		if IsError(err, ErrorCodeNotFound) {
			return nil, resp, nil
		}
		return nil, resp, err
	}

	return InferenceTokenFromSchema(respBody.InferenceToken), resp, nil
}

// GetByName retrieves an [InferenceToken] by its name. If the [InferenceToken] does not exist, nil is returned.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_tokens
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) GetByName(ctx context.Context, name string) (*InferenceToken, *Response, error) {
	return firstByName(name, func() ([]*InferenceToken, *Response, error) {
		return c.List(ctx, InferenceTokenListOpts{Name: name})
	})
}

// Get retrieves an [InferenceToken] either by its ID or by its name, depending on whether
// the input can be parsed as an integer. If no matching [InferenceToken] is found, it returns nil.
//
// When fetching by ID, see [InferenceTokenClient.GetByID].
// When fetching by name, see [InferenceTokenClient.GetByName].
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) Get(ctx context.Context, idOrName string) (*InferenceToken, *Response, error) {
	return getByIDOrName(ctx, c.GetByID, c.GetByName, idOrName)
}

// InferenceTokenListOpts specifies options for listing [InferenceToken].
type InferenceTokenListOpts struct {
	ListOpts
	Name               string
	InferenceTokenType *InferenceTokenType
	Sort               []string
}

func (l InferenceTokenListOpts) Values() url.Values {
	vals := l.ListOpts.Values()

	if t := l.InferenceTokenType; t != nil {
		switch {
		case t.Name != "":
			vals.Add("inference_token_type", t.Name)
		case t.ID != 0:
			vals.Add("inference_token_type", strconv.FormatInt(t.ID, 10))
		}
	}

	if l.Name != "" {
		vals.Add("name", l.Name)
	}
	for _, sort := range l.Sort {
		vals.Add("sort", sort)
	}
	return vals
}

// List returns a paginated list of [InferenceToken] with the given options.
//
// Please note that filters specified in opts are not taken into account
// when their value corresponds to their zero value or when they are empty.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_tokens
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) List(ctx context.Context, opts InferenceTokenListOpts) ([]*InferenceToken, *Response, error) {
	const opPath = "/inference_tokens?%s"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, opts.Values().Encode())

	respBody, resp, err := getRequest[schema.InferenceTokenListResponse](ctx, c.client, reqPath)
	if err != nil {
		return nil, resp, err
	}

	return allFromSchemaFunc(respBody.InferenceTokens, InferenceTokenFromSchema), resp, nil
}

// AllWithOpts returns all [InferenceToken] with the given options.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_tokens
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) AllWithOpts(ctx context.Context, opts InferenceTokenListOpts) ([]*InferenceToken, error) {
	if opts.ListOpts.PerPage == 0 {
		opts.ListOpts.PerPage = 50
	}
	return iterPages(func(page int) ([]*InferenceToken, *Response, error) {
		opts.Page = page
		return c.List(ctx, opts)
	})
}

// All returns all [InferenceToken].
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_tokens
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) All(ctx context.Context) ([]*InferenceToken, error) {
	return c.AllWithOpts(ctx, InferenceTokenListOpts{})
}

// InferenceTokenCreateOpts defines the request to create an [InferenceToken].
type InferenceTokenCreateOpts struct {
	Name               string
	CostCap            *InferenceTokenOptsCostCap
	InferenceTokenType *InferenceTokenType
	Labels             map[string]string
}

// InferenceTokenOptsCostCap specifies the cost cap when creating or updating an [InferenceToken].
type InferenceTokenOptsCostCap struct {
	Net string
}

// InferenceTokenCreateResult is the result of creating an [InferenceToken]. Key holds
// the secret key of the token, which is only returned on creation.
type InferenceTokenCreateResult struct {
	InferenceToken *InferenceToken
	Key            string
}

// Create creates a new [InferenceToken] with the given options.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/create_inference_token
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) Create(ctx context.Context, opts InferenceTokenCreateOpts) (*InferenceTokenCreateResult, *Response, error) {
	const opPath = "/inference_tokens"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	result := &InferenceTokenCreateResult{}
	reqPath := opPath
	reqBody := SchemaFromInferenceTokenCreateOpts(opts)

	respBody, resp, err := postRequest[schema.InferenceTokenCreateResponse](ctx, c.client, reqPath, reqBody)
	if err != nil {
		return result, resp, err
	}

	result.InferenceToken = InferenceTokenFromSchema(respBody.InferenceToken)
	result.Key = respBody.Key

	return result, resp, nil
}

// InferenceTokenUpdateOpts defines the request to update an [InferenceToken].
type InferenceTokenUpdateOpts struct {
	Name    string
	CostCap *InferenceTokenOptsCostCap
	Labels  map[string]string
}

// Update updates an [InferenceToken] with the given options.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/update_inference_token
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) Update(ctx context.Context, inferenceToken *InferenceToken, opts InferenceTokenUpdateOpts) (*InferenceToken, *Response, error) {
	const opPath = "/inference_tokens/%d"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, inferenceToken.ID)
	reqBody := SchemaFromInferenceTokenUpdateOpts(opts)

	respBody, resp, err := putRequest[schema.InferenceTokenGetResponse](ctx, c.client, reqPath, reqBody)
	if err != nil {
		return nil, resp, err
	}

	return InferenceTokenFromSchema(respBody.InferenceToken), resp, nil
}

// Delete deletes an [InferenceToken].
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/delete_inference_token
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) Delete(ctx context.Context, inferenceToken *InferenceToken) (*Response, error) {
	const opPath = "/inference_tokens/%d"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, inferenceToken.ID)

	return deleteRequestNoResult(ctx, c.client, reqPath)
}

// InferenceTokenModelListOpts specifies options for listing [InferenceTokenModel]
// for an [InferenceToken].
type InferenceTokenModelListOpts struct {
	ListOpts
}

func (l InferenceTokenModelListOpts) Values() url.Values {
	return l.ListOpts.Values()
}

// ListModels returns a paginated list of [InferenceTokenModel] for an [InferenceToken]
// with the given options.
//
// Please note that filters specified in opts are not taken into account
// when their value corresponds to their zero value or when they are empty.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_token_models
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) ListModels(
	ctx context.Context,
	inferenceToken *InferenceToken,
	opts InferenceTokenModelListOpts,
) ([]*InferenceTokenModel, *Response, error) {
	const opPath = "/inference_tokens/%d/models?%s"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, inferenceToken.ID, opts.Values().Encode())

	respBody, resp, err := getRequest[schema.InferenceTokenModelListResponse](ctx, c.client, reqPath)
	if err != nil {
		return nil, resp, err
	}

	return allFromSchemaFunc(respBody.Models, InferenceTokenModelFromSchema), resp, nil
}

// AllModelsWithOpts returns a list of all [InferenceTokenModel] for an [InferenceToken]
// with the given options.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_token_models
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) AllModelsWithOpts(
	ctx context.Context,
	inferenceToken *InferenceToken,
	opts InferenceTokenModelListOpts,
) ([]*InferenceTokenModel, error) {
	if opts.ListOpts.PerPage == 0 {
		opts.ListOpts.PerPage = 50
	}
	return iterPages(func(page int) ([]*InferenceTokenModel, *Response, error) {
		opts.Page = page
		return c.ListModels(ctx, inferenceToken, opts)
	})
}

// AllModels returns a list of all [InferenceTokenModel] for an [InferenceToken].
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-tokens/list_inference_token_models
//
// Experimental: [InferenceTokenClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceTokenClient) AllModels(ctx context.Context, inferenceToken *InferenceToken) ([]*InferenceTokenModel, error) {
	return c.AllModelsWithOpts(ctx, inferenceToken, InferenceTokenModelListOpts{})
}
