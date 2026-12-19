package schema

type InferenceTokenType struct {
	ID          int64                     `json:"id"`
	Name        string                    `json:"name"`
	Kind        string                    `json:"kind"`
	Description string                    `json:"description"`
	Available   bool                      `json:"available"`
	Prices      *InferenceTokenTypePrices `json:"prices"`
	DeprecatableResource
}

type InferenceTokenTypePrices struct {
	Hourly  Price `json:"hourly"`
	Monthly Price `json:"monthly"`
}

type InferenceTokenTypeGetResponse struct {
	InferenceTokenType InferenceTokenType `json:"inference_token_type"`
}

type InferenceTokenTypeListResponse struct {
	InferenceTokenTypes []InferenceTokenType `json:"inference_token_types"`
}
