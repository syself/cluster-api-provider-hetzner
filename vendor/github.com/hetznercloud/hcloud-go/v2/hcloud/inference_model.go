package hcloud

import (
	"context"
	"fmt"
	"net/url"

	"github.com/hetznercloud/hcloud-go/v2/hcloud/exp/ctxutil"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
)

// InferenceModel represents an Inference Model in the Hetzner API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models
type InferenceModel struct {
	ID            int64
	Name          string
	Description   string
	Category      string
	Tasks         []string
	ContextSize   *int64
	ParameterSize *string
	Quantization  *string
	Icon          *string
	Prices        InferenceModelPrices
	DeprecatableResource
}

// InferenceModelPrices represents the batched and unbatched prices of an [InferenceModel].
type InferenceModelPrices struct {
	Batched   InferenceModelBatchedPrices
	Unbatched InferenceModelUnbatchedPrices
}

// InferenceModelBatchedPrices represents the batched prices of an [InferenceModel].
type InferenceModelBatchedPrices struct {
	Cached *Price
	Hours  *Price
	Input  *Price
	Output *Price
}

// InferenceModelUnbatchedPrices represents the unbatched prices of an [InferenceModel].
type InferenceModelUnbatchedPrices struct {
	Cached *Price
	Hours  *Price
	Input  *Price
	Output *Price
}

// InferenceModelClient is a client for the Inference Model API.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
type InferenceModelClient struct {
	client *Client
}

// GetByID retrieves an [InferenceModel] by its ID. If the [InferenceModel] does not exist, nil is returned.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models/get_inference_model
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceModelClient) GetByID(ctx context.Context, id int64) (*InferenceModel, *Response, error) {
	const opPath = "/inference_models/%d"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, id)

	respBody, resp, err := getRequest[schema.InferenceModelGetResponse](ctx, c.client, reqPath)
	if err != nil {
		if IsError(err, ErrorCodeNotFound) {
			return nil, resp, nil
		}
		return nil, resp, err
	}

	return InferenceModelFromSchema(respBody.InferenceModel), resp, nil
}

// GetByName retrieves an [InferenceModel] by its name. If the [InferenceModel] does not exist, nil is returned.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models/list_inference_models
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceModelClient) GetByName(ctx context.Context, name string) (*InferenceModel, *Response, error) {
	return firstByName(name, func() ([]*InferenceModel, *Response, error) {
		return c.List(ctx, InferenceModelListOpts{Name: name})
	})
}

// Get retrieves an [InferenceModel] either by its ID or by its name, depending on whether
// the input can be parsed as an integer. If no matching [InferenceModel] is found, it returns nil.
//
// When fetching by ID, see [InferenceModelClient.GetByID].
// When fetching by name, see [InferenceModelClient.GetByName].
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceModelClient) Get(ctx context.Context, idOrName string) (*InferenceModel, *Response, error) {
	return getByIDOrName(ctx, c.GetByID, c.GetByName, idOrName)
}

// InferenceModelListOpts specifies options for listing [InferenceModel].
type InferenceModelListOpts struct {
	ListOpts
	Name string
}

func (l InferenceModelListOpts) Values() url.Values {
	vals := l.ListOpts.Values()
	if l.Name != "" {
		vals.Add("name", l.Name)
	}
	return vals
}

// List returns a paginated list of [InferenceModel] with the given options.
//
// Please note that filters specified in opts are not taken into account
// when their value corresponds to their zero value or when they are empty.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models/list_inference_models
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceModelClient) List(ctx context.Context, opts InferenceModelListOpts) ([]*InferenceModel, *Response, error) {
	const opPath = "/inference_models?%s"
	ctx = ctxutil.SetOpPath(ctx, opPath)

	reqPath := fmt.Sprintf(opPath, opts.Values().Encode())

	respBody, resp, err := getRequest[schema.InferenceModelListResponse](ctx, c.client, reqPath)
	if err != nil {
		return nil, resp, err
	}

	return allFromSchemaFunc(respBody.InferenceModels, InferenceModelFromSchema), resp, nil
}

// AllWithOpts returns all [InferenceModel] with the given options.
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models/list_inference_models
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceModelClient) AllWithOpts(ctx context.Context, opts InferenceModelListOpts) ([]*InferenceModel, error) {
	if opts.ListOpts.PerPage == 0 {
		opts.ListOpts.PerPage = 50
	}
	return iterPages(func(page int) ([]*InferenceModel, *Response, error) {
		opts.Page = page
		return c.List(ctx, opts)
	})
}

// All returns all [InferenceModel].
//
// See https://docs.hetzner.cloud/reference/hetzner#tag/inference-models/list_inference_models
//
// Experimental: [InferenceModelClient] is experimental, breaking changes may occur within minor releases.
// See https://github.com/hetznercloud/hcloud-go/issues/975 for more details.
func (c *InferenceModelClient) All(ctx context.Context) ([]*InferenceModel, error) {
	return c.AllWithOpts(ctx, InferenceModelListOpts{})
}
