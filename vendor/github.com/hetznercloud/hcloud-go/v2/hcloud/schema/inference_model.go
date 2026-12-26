package schema

type InferenceModel struct {
	ID            int64                `json:"id"`
	Name          string               `json:"name"`
	Description   string               `json:"description"`
	Category      *string              `json:"category"`
	Tasks         []string             `json:"tasks"`
	ContextSize   *int64               `json:"context_size"`
	ParameterSize *string              `json:"parameter_size"`
	Quantization  *string              `json:"quantization"`
	Icon          *string              `json:"icon"`
	Prices        InferenceModelPrices `json:"prices"`
	DeprecatableResource
}

type InferenceModelPrices struct {
	Batched   InferenceModelUnitPrices `json:"batched"`
	Unbatched InferenceModelUnitPrices `json:"unbatched"`
}

type InferenceModelUnitPrices struct {
	Cached *Price `json:"cached"`
	Hours  *Price `json:"hours"`
	Input  *Price `json:"input"`
	Output *Price `json:"output"`
}

type InferenceModelGetResponse struct {
	InferenceModel InferenceModel `json:"inference_model"`
}

type InferenceModelListResponse struct {
	InferenceModels []InferenceModel `json:"inference_models"`
}
