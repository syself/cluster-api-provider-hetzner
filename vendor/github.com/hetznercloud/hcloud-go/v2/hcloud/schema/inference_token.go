package schema

import "time"

type InferenceToken struct {
	ID                 int64              `json:"id"`
	Name               string             `json:"name"`
	InferenceTokenType InferenceTokenType `json:"inference_token_type"`
	KeyPrefix          string             `json:"key_prefix"`
	Labels             map[string]string  `json:"labels"`
	CostCap            *Price             `json:"cost_cap"`
	Usage              Price              `json:"usage"`
	Created            time.Time          `json:"created"`
}

type InferenceTokenModel struct {
	ID             int64                     `json:"id"`
	Name           string                    `json:"name"`
	Description    string                    `json:"description"`
	InferenceToken int64                     `json:"inference_token"`
	Category       *string                   `json:"category"`
	Tasks          []string                  `json:"tasks"`
	RequestLimit   int                       `json:"request_limit"`
	ContextSize    *int64                    `json:"context_size"`
	ParameterSize  *string                   `json:"parameter_size"`
	Quantization   *string                   `json:"quantization"`
	Icon           *string                   `json:"icon"`
	Usages         InferenceTokenModelUsages `json:"usages"`
	DeprecatableResource
}

type InferenceTokenModelUsages struct {
	Batched   InferenceTokenModelUsageBatched   `json:"batched"`
	Unbatched InferenceTokenModelUsageUnbatched `json:"unbatched"`
}

type InferenceTokenModelUsageBatched struct {
	Cached *InferenceTokenModelUsage `json:"cached"`
	Hours  *InferenceTokenModelUsage `json:"hours"`
	Input  *InferenceTokenModelUsage `json:"input"`
	Output *InferenceTokenModelUsage `json:"output"`
}

type InferenceTokenModelUsageUnbatched struct {
	Cached *InferenceTokenModelUsage `json:"cached"`
	Hours  *InferenceTokenModelUsage `json:"hours"`
	Input  *InferenceTokenModelUsage `json:"input"`
	Output *InferenceTokenModelUsage `json:"output"`
}

type InferenceTokenModelUsage struct {
	Amount string `json:"amount"`
	Usage  Price  `json:"usage"`
}

type InferenceTokenGetResponse struct {
	InferenceToken InferenceToken `json:"inference_token"`
}

type InferenceTokenListResponse struct {
	InferenceTokens []InferenceToken `json:"inference_tokens"`
}

type InferenceTokenModelListResponse struct {
	Models []InferenceTokenModel `json:"models"`
}

type InferenceTokenCreateRequest struct {
	Name               string                        `json:"name"`
	CostCap            *InferenceTokenRequestCostCap `json:"cost_cap,omitempty"`
	InferenceTokenType IDOrName                      `json:"inference_token_type"`
	Labels             map[string]string             `json:"labels,omitempty"`
}

type InferenceTokenRequestCostCap struct {
	Net string `json:"net"`
}

type InferenceTokenCreateResponse struct {
	InferenceToken InferenceToken `json:"inference_token"`
	Key            string         `json:"key"`
}

type InferenceTokenUpdateRequest struct {
	Name    string                        `json:"name,omitempty"`
	CostCap *InferenceTokenRequestCostCap `json:"cost_cap,omitempty"`
	Labels  *map[string]string            `json:"labels,omitempty"`
}
