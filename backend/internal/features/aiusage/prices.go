package aiusage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// commonPricesAsOf dates the starting list: list prices change, and Obzly
// doesn't fetch them, so users review each one.
const commonPricesAsOf = "2026-12-20"

const (
	maxModelPrices     = 500
	maxPricePerMillion = 100_000
	seenWindow         = 24 * time.Hour
)

// ModelPrice is USD per million tokens for a model name: exact, or a prefix
// ending in "*". Cached input defaults to the input price when unset.
type ModelPrice struct {
	ID                    uuid.UUID `json:"id"                    gorm:"column:id;primaryKey"`
	ProjectID             uuid.UUID `json:"projectId"             gorm:"column:project_id"`
	Model                 string    `json:"model"                 gorm:"column:model"`
	InputPerMillion       float64   `json:"inputPerMillion"       gorm:"column:input_per_million"`
	OutputPerMillion      float64   `json:"outputPerMillion"      gorm:"column:output_per_million"`
	CachedInputPerMillion *float64  `json:"cachedInputPerMillion" gorm:"column:cached_input_per_million"`
	// CacheWritePerMillion prices tokens written to the prompt cache; the
	// input price when nil.
	CacheWritePerMillion *float64  `json:"cacheWritePerMillion" gorm:"column:cache_write_per_million"`
	CreatedAt            time.Time `json:"createdAt"            gorm:"column:created_at"`
	UpdatedAt            time.Time `json:"updatedAt"            gorm:"column:updated_at"`
}

func (ModelPrice) TableName() string { return "ai_model_prices" }

type ModelPriceRequest struct {
	Model                 string   `json:"model"`
	InputPerMillion       float64  `json:"inputPerMillion"`
	OutputPerMillion      float64  `json:"outputPerMillion"`
	CachedInputPerMillion *float64 `json:"cachedInputPerMillion"`
	CacheWritePerMillion  *float64 `json:"cacheWritePerMillion"`
}

// FillCommonPricesRequest picks models from the suggested list: Models
// adds those without a price (every one when nil); Update also replaces
// the prices of the named models that differ from the list.
type FillCommonPricesRequest struct {
	Models []string `json:"models"`
	Update bool     `json:"update"`
}

// SuggestedPriceDTO is one model of the starting list and how the
// project's price compares: "missing", "same" or "different" (Current).
type SuggestedPriceDTO struct {
	ModelPriceRequest
	Status  string             `json:"status"`
	Current *ModelPriceRequest `json:"current,omitempty"`
}

type SuggestedPricesResponseDTO struct {
	AsOf   string              `json:"asOf"`
	Prices []SuggestedPriceDTO `json:"prices"`
}

type ModelPriceRowDTO struct {
	ModelPrice
	// SeenCalls: LLM calls in the last 24 h this price applies to (-1 when
	// the spans couldn't be read).
	SeenCalls int64 `json:"seenCalls"`
}

type SeenModelDTO struct {
	Model string `json:"model"`
	Calls int64  `json:"calls"`
}

type ModelPricesResponseDTO struct {
	Prices []ModelPriceRowDTO `json:"prices"`
	// UnpricedModels were seen in LLM calls in the last 24 h without a price.
	UnpricedModels []SeenModelDTO `json:"unpricedModels"`
	SeenError      string         `json:"seenError,omitempty"`
}

type FillCommonPricesResponseDTO struct {
	Added   int      `json:"added"`
	Updated int      `json:"updated"`
	AsOf    string   `json:"asOf"`
	Models  []string `json:"models"`
}

// commonPrices is a starting list of public list prices (USD per 1M tokens;
// standard tier, text, the shortest-prompt tier), checked against the
// providers' pricing pages on commonPricesAsOf. Cache writes are the
// shortest cache lifetime's price. A longer prefix wins in matchPrice, so
// "claude-opus-5-5*" prices claude-opus-5-5 and "claude-opus-5*" the rest.
var commonPrices = []ModelPriceRequest{
	// Anthropic
	listPrice("claude-fable-5-2*", 8, 40, 0.2, 10),
	listPrice("claude-opus-5-5*", 4, 20, 0.2, 5),
	listPrice("claude-opus-5*", 5, 25, 0.5, 6.25),
	listPrice("claude-opus-4-8*", 5, 25, 0.5, 6.25),
	listPrice("claude-opus-4-7*", 5, 25, 0.5, 6.25),
	listPrice("claude-opus-4-6*", 5, 25, 0.5, 6.25),
	listPrice("claude-opus-4-5*", 5, 25, 0.5, 6.25),
	listPrice("claude-opus-4-1*", 15, 75, 1.5, 18.75),
	listPrice("claude-sonnet-5-5*", 2, 10, 0.1, 2.5),
	listPrice("claude-sonnet-5*", 2, 10, 0.2, 2.5),
	listPrice("claude-sonnet-4-6*", 3, 15, 0.3, 3.75),
	listPrice("claude-sonnet-4-5*", 3, 15, 0.3, 3.75),
	// Prompts up to 100k tokens; longer ones cost five times as much.
	listPrice("claude-haiku-5-5*", 0.1, 0.5, 0.01, 0.125),
	listPrice("claude-haiku-4-5*", 1, 5, 0.1, 1.25),
	// OpenAI
	listPrice("gpt-6.3-astra*", 8, 40, 0.4, 10),
	listPrice("gpt-6.2-astra*", 8, 40, 0.4, 10),
	listPrice("gpt-6-astra*", 10, 50, 1, 12.5),
	listPrice("gpt-6.2-sol*", 2, 10, 0.1, 2.5),
	listPrice("gpt-6.1-sol*", 2, 10, 0.1, 2.5),
	listPrice("gpt-6-sol*", 2, 10, 0.2, 2.5),
	listPrice("gpt-6.1-terra*", 1, 5, 0.05, 1.25),
	listPrice("gpt-6-luna*", 0.1, 0.5, 0.01, 0.125),
	listPrice("gpt-5.6-sol*", 5, 30, 0.5, 6.25),
	listPrice("gpt-5.6-terra*", 2, 12, 0.2, 2.5),
	listPrice("gpt-5.6-luna*", 0.2, 1.2, 0.02, 0.25),
	listPrice("gpt-5.5*", 5, 30, 0.5, -1),
	listPrice("gpt-5.4*", 2.5, 15, 0.25, -1),
	listPrice("gpt-5.4-mini*", 0.75, 4.5, 0.075, -1),
	listPrice("gpt-5.4-nano*", 0.2, 1.25, 0.02, -1),
	listPrice("gpt-5.2*", 1.75, 14, 0.175, -1),
	listPrice("gpt-5.1*", 1.25, 10, 0.125, -1),
	listPrice("gpt-4.1*", 2, 8, 0.5, -1),
	listPrice("gpt-4.1-mini*", 0.4, 1.6, 0.1, -1),
	listPrice("gpt-4o*", 2.5, 10, 1.25, -1),
	listPrice("gpt-4o-mini*", 0.15, 0.6, 0.075, -1),
	listPrice("text-embedding-3-small", 0.02, 0, -1, -1),
	listPrice("text-embedding-3-large", 0.13, 0, -1, -1),
	// Google Gemini API (paid tier)
	listPrice("gemini-4-carbon*", 4, 20, 0.2, -1),
	listPrice("gemini-4-neon*", 3, 15, 0.15, -1),
	listPrice("gemini-4-hydrogen*", 1.5, 7.5, 0.075, -1),
	listPrice("gemini-helium*", 1.5, 7.5, 0.075, -1),
	// The price from 2027-01-01 (half until then).
	listPrice("gemini-3.8-flash*", 1.5, 7.5, 0.15, -1),
	listPrice("gemini-3.6-flash*", 1.5, 7.5, 0.15, -1),
	listPrice("gemini-3.5-flash-lite*", 0.3, 2.5, 0.03, -1),
	listPrice("gemini-3.1-pro*", 2, 12, 0.2, -1),
	listPrice("gemini-3.1-flash-lite*", 0.25, 1.5, 0.025, -1),
	listPrice("gemini-3-flash*", 0.5, 3, 0.05, -1),
	listPrice("gemini-2.5-pro*", 1.25, 10, 0.125, -1),
	listPrice("gemini-2.5-flash*", 0.3, 2.5, 0.03, -1),
	listPrice("gemini-2.5-flash-lite*", 0.1, 0.4, 0.01, -1),
	// Amazon Bedrock, us-east-1 on demand; matchPrice drops a region
	// prefix such as "us." from inference profile ids.
	listPrice("amazon.nova-micro-v1*", 0.035, 0.14, 0.00875, 0),
	listPrice("amazon.nova-lite-v1*", 0.06, 0.24, 0.015, 0),
	listPrice("amazon.nova-pro-v1*", 0.8, 3.2, 0.2, 0),
	listPrice("amazon.nova-2-lite-v1*", 0.33, 2.75, 0.0825, 0),
	listPrice("meta.llama4-maverick-17b*", 0.24, 0.97, -1, -1),
	listPrice("meta.llama4-scout-17b*", 0.17, 0.66, -1, -1),
	listPrice("meta.llama3-3-70b*", 0.72, 0.72, -1, -1),
	listPrice("mistral.mistral-large-3*", 0.5, 1.5, -1, -1),
	listPrice("mistral.devstral-2*", 0.4, 2, -1, -1),
	// Mistral API
	listPrice("mistral-large-latest", 0.7, 2.1, 0.07, -1),
	listPrice("mistral-large-4*", 0.7, 2.1, 0.07, -1),
	listPrice("mistral-small-latest", 0.15, 0.6, -1, -1),
	listPrice("mistral-small-2603*", 0.15, 0.6, -1, -1),
	listPrice("mistral-5-flash*", 0.21, 0.6, 0.025, -1),
}

var ErrNotFound = errors.New("not found")

// bedrockRegionPrefixes start cross-region inference profile ids
// (us.anthropic.claude-...).
var bedrockRegionPrefixes = map[string]bool{
	"us":     true,
	"eu":     true,
	"apac":   true,
	"global": true,
	"us-gov": true,
	"jp":     true,
	"au":     true,
	"ca":     true,
}

func (s *AIUsageService) ListModelPrices(ctx context.Context, projectID uuid.UUID) (*ModelPricesResponseDTO, error) {
	prices, err := loadPrices(projectID)
	if err != nil {
		return nil, err
	}
	response := &ModelPricesResponseDTO{
		Prices:         make([]ModelPriceRowDTO, 0, len(prices)),
		UnpricedModels: []SeenModelDTO{},
	}

	now := time.Now().UTC()
	seen, seenErr := seenModels(ctx, projectID, now.Add(-seenWindow), now)
	calls := map[uuid.UUID]int64{}
	if seenErr != nil {
		response.SeenError = "Couldn't read the last 24 hours of LLM calls"
	}
	for _, model := range seen {
		if price := matchPrice(prices, model.Model); price != nil {
			calls[price.ID] += model.Calls
		} else {
			response.UnpricedModels = append(response.UnpricedModels, model)
		}
	}
	for _, price := range prices {
		row := ModelPriceRowDTO{ModelPrice: *price, SeenCalls: calls[price.ID]}
		if seenErr != nil {
			row.SeenCalls = -1
		}
		response.Prices = append(response.Prices, row)
	}
	return response, nil
}

func (s *AIUsageService) CreateModelPrice(
	projectID uuid.UUID, request ModelPriceRequest, userID uuid.UUID,
) (*ModelPrice, error) {
	if err := validatePrice(&request); err != nil {
		return nil, err
	}
	var count int64
	if err := storage.GetDb().Model(&ModelPrice{}).Where("project_id = ?", projectID).Count(&count).Error; err != nil {
		return nil, err
	}
	if count >= maxModelPrices {
		return nil, fmt.Errorf("%w: at most %d model prices", ErrInvalidRequest, maxModelPrices)
	}
	if exists, err := priceExists(projectID, request.Model, uuid.Nil); err != nil || exists {
		return nil, duplicatePrice(err, request.Model)
	}
	now := time.Now().UTC()
	price := &ModelPrice{ID: uuid.New(), ProjectID: projectID, CreatedAt: now, UpdatedAt: now}
	applyPrice(price, request)
	if err := storage.GetDb().Create(price).Error; err != nil {
		return nil, fmt.Errorf("failed to save model price: %w", err)
	}
	s.audit.WriteAuditLog("AI model price added: "+price.Model, &userID, &projectID)
	return price, nil
}

func (s *AIUsageService) UpdateModelPrice(
	projectID, priceID uuid.UUID, request ModelPriceRequest, userID uuid.UUID,
) (*ModelPrice, error) {
	if err := validatePrice(&request); err != nil {
		return nil, err
	}
	var price ModelPrice
	if err := storage.GetDb().Where("project_id = ? AND id = ?", projectID, priceID).First(&price).Error; err != nil {
		return nil, notFound(err)
	}
	if exists, err := priceExists(projectID, request.Model, priceID); err != nil || exists {
		return nil, duplicatePrice(err, request.Model)
	}
	applyPrice(&price, request)
	price.UpdatedAt = time.Now().UTC()
	if err := storage.GetDb().Save(&price).Error; err != nil {
		return nil, fmt.Errorf("failed to save model price: %w", err)
	}
	s.audit.WriteAuditLog("AI model price changed: "+price.Model, &userID, &projectID)
	return &price, nil
}

func (s *AIUsageService) DeleteModelPrice(projectID, priceID uuid.UUID, userID uuid.UUID) error {
	result := storage.GetDb().Where("project_id = ? AND id = ?", projectID, priceID).Delete(&ModelPrice{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	s.audit.WriteAuditLog("AI model price deleted: "+priceID.String(), &userID, &projectID)
	return nil
}

// SuggestedPrices is the starting list beside the project's prices.
func (s *AIUsageService) SuggestedPrices(projectID uuid.UUID) (*SuggestedPricesResponseDTO, error) {
	prices, err := loadPrices(projectID)
	if err != nil {
		return nil, err
	}
	have := pricesByModel(prices)
	response := &SuggestedPricesResponseDTO{
		AsOf:   commonPricesAsOf,
		Prices: make([]SuggestedPriceDTO, 0, len(commonPrices)),
	}
	for _, common := range commonPrices {
		suggested := SuggestedPriceDTO{ModelPriceRequest: common, Status: "missing"}
		if current := have[strings.ToLower(common.Model)]; current != nil {
			suggested.Status = "same"
			if !samePrice(current, common) {
				suggested.Status = "different"
				suggested.Current = &ModelPriceRequest{
					Model:                 current.Model,
					InputPerMillion:       current.InputPerMillion,
					OutputPerMillion:      current.OutputPerMillion,
					CachedInputPerMillion: current.CachedInputPerMillion,
					CacheWritePerMillion:  current.CacheWritePerMillion,
				}
			}
		}
		response.Prices = append(response.Prices, suggested)
	}
	return response, nil
}

// FillCommonPrices adds the chosen models of the starting list that have
// no price yet, and with request.Update replaces the chosen ones that differ.
func (s *AIUsageService) FillCommonPrices(
	projectID uuid.UUID, request FillCommonPricesRequest, userID uuid.UUID,
) (*FillCommonPricesResponseDTO, error) {
	prices, err := loadPrices(projectID)
	if err != nil {
		return nil, err
	}
	have := pricesByModel(prices)
	var chosen map[string]bool
	if request.Models != nil {
		chosen = map[string]bool{}
		for _, model := range request.Models {
			chosen[strings.ToLower(strings.TrimSpace(model))] = true
		}
	}
	adding := 0
	for _, common := range commonPrices {
		key := strings.ToLower(common.Model)
		if (chosen == nil || chosen[key]) && have[key] == nil {
			adding++
		}
	}
	if len(prices)+adding > maxModelPrices {
		return nil, fmt.Errorf("%w: at most %d model prices", ErrInvalidRequest, maxModelPrices)
	}
	response := &FillCommonPricesResponseDTO{AsOf: commonPricesAsOf, Models: []string{}}
	now := time.Now().UTC()
	err = storage.GetDb().Transaction(func(tx *gorm.DB) error {
		for _, common := range commonPrices {
			key := strings.ToLower(common.Model)
			if chosen != nil && !chosen[key] {
				continue
			}
			if current := have[key]; current != nil {
				if !request.Update || samePrice(current, common) {
					continue
				}
				applyPrice(current, common)
				current.UpdatedAt = now
				if err := tx.Save(current).Error; err != nil {
					return err
				}
				response.Updated++
				response.Models = append(response.Models, current.Model)
				continue
			}
			price := &ModelPrice{ID: uuid.New(), ProjectID: projectID, CreatedAt: now, UpdatedAt: now}
			applyPrice(price, common)
			if err := tx.Create(price).Error; err != nil {
				return err
			}
			response.Added++
			response.Models = append(response.Models, price.Model)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add model prices: %w", err)
	}
	if response.Added+response.Updated > 0 {
		s.audit.WriteAuditLog(fmt.Sprintf("AI model prices: added %d and updated %d from the list as of %s",
			response.Added, response.Updated, commonPricesAsOf), &userID, &projectID)
	}
	return response, nil
}

// matchPrice is the price for model: an exact name first, else the longest
// matching prefix. Case-insensitive.
func matchPrice(prices []*ModelPrice, model string) *ModelPrice {
	if price := matchPriceExactly(prices, model); price != nil {
		return price
	}
	// Bedrock inference profiles prefix the model id with a region.
	if prefix, rest, ok := strings.Cut(model, "."); ok && bedrockRegionPrefixes[strings.ToLower(prefix)] {
		return matchPriceExactly(prices, rest)
	}
	return nil
}

func matchPriceExactly(prices []*ModelPrice, model string) *ModelPrice {
	model = strings.ToLower(model)
	var best *ModelPrice
	bestLength := -1
	for _, price := range prices {
		name := strings.ToLower(price.Model)
		if name == model {
			return price
		}
		if prefix, ok := strings.CutSuffix(name, "*"); ok && strings.HasPrefix(model, prefix) &&
			len(prefix) > bestLength {
			best, bestLength = price, len(prefix)
		}
	}
	return best
}

// cost of one call's tokens. Cached tokens are part of the input tokens
// (GenAI semantic conventions), billed at the cached price.
// cost prices a call's tokens. Input counts every input token, cache reads
// and writes included (the GenAI conventions' input_tokens).
func (p *ModelPrice) cost(input, output, cached, cacheWrite float64) float64 {
	cachedPrice, writePrice := p.InputPerMillion, p.InputPerMillion
	if p.CachedInputPerMillion != nil {
		cachedPrice = *p.CachedInputPerMillion
	}
	if p.CacheWritePerMillion != nil {
		writePrice = *p.CacheWritePerMillion
	}
	cached = math.Min(cached, input)
	cacheWrite = math.Min(cacheWrite, input-cached)
	return ((input-cached-cacheWrite)*p.InputPerMillion + cached*cachedPrice + cacheWrite*writePrice +
		output*p.OutputPerMillion) / 1e6
}

// cacheSavings is what cache reads saved against the input price, less
// what cache writes cost above it.
func (p *ModelPrice) cacheSavings(input, cached, cacheWrite float64) float64 {
	cached = math.Min(cached, input)
	cacheWrite = math.Min(cacheWrite, input-cached)
	return p.cost(input, 0, 0, 0) - p.cost(input, 0, cached, cacheWrite)
}

func loadPrices(projectID uuid.UUID) ([]*ModelPrice, error) {
	var prices []*ModelPrice
	err := storage.GetDb().Where("project_id = ?", projectID).Order("lower(model)").Find(&prices).Error
	return prices, err
}

func seenModels(ctx context.Context, projectID uuid.UUID, from, to time.Time) ([]SeenModelDTO, error) {
	rows, err := queryLLM(ctx, projectID, from, to, 0,
		`SELECT model, count(*)::BIGINT FROM llm WHERE model <> '' GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 500`)
	if err != nil {
		return nil, err
	}
	seen := make([]SeenModelDTO, 0, len(rows))
	for _, r := range rows {
		seen = append(seen, SeenModelDTO{Model: toString(r[0]), Calls: toInt(r[1])})
	}
	sort.SliceStable(seen, func(i, j int) bool { return seen[i].Calls > seen[j].Calls })
	return seen, nil
}

func validatePrice(request *ModelPriceRequest) error {
	request.Model = strings.TrimSpace(request.Model)
	switch {
	case request.Model == "" || len(request.Model) > 200:
		return fmt.Errorf("%w: a model name of up to 200 characters is required", ErrInvalidRequest)
	case strings.Contains(strings.TrimSuffix(request.Model, "*"), "*"):
		return fmt.Errorf("%w: '*' is only allowed at the end, as a prefix match", ErrInvalidRequest)
	}
	for _, value := range []*float64{
		&request.InputPerMillion, &request.OutputPerMillion, request.CachedInputPerMillion, request.CacheWritePerMillion,
	} {
		if value != nil && (math.IsNaN(*value) || *value < 0 || *value > maxPricePerMillion) {
			return fmt.Errorf("%w: prices must be between 0 and %d USD per million tokens",
				ErrInvalidRequest, maxPricePerMillion)
		}
	}
	return nil
}

func applyPrice(price *ModelPrice, request ModelPriceRequest) {
	price.Model, price.InputPerMillion, price.OutputPerMillion = request.Model, request.InputPerMillion, request.OutputPerMillion
	price.CachedInputPerMillion, price.CacheWritePerMillion = request.CachedInputPerMillion, request.CacheWritePerMillion
}

func pricesByModel(prices []*ModelPrice) map[string]*ModelPrice {
	byModel := make(map[string]*ModelPrice, len(prices))
	for _, price := range prices {
		byModel[strings.ToLower(price.Model)] = price
	}
	return byModel
}

func samePrice(price *ModelPrice, request ModelPriceRequest) bool {
	same := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return price.InputPerMillion == request.InputPerMillion && price.OutputPerMillion == request.OutputPerMillion &&
		same(price.CachedInputPerMillion, request.CachedInputPerMillion) &&
		same(price.CacheWritePerMillion, request.CacheWritePerMillion)
}

// listPrice is a starting-list entry; a negative cache price means none.
func listPrice(model string, input, output, cachedInput, cacheWrite float64) ModelPriceRequest {
	price := ModelPriceRequest{Model: model, InputPerMillion: input, OutputPerMillion: output}
	if cachedInput >= 0 {
		price.CachedInputPerMillion = ptr(cachedInput)
	}
	if cacheWrite >= 0 {
		price.CacheWritePerMillion = ptr(cacheWrite)
	}
	return price
}

func priceExists(projectID uuid.UUID, model string, except uuid.UUID) (bool, error) {
	var count int64
	err := storage.GetDb().Model(&ModelPrice{}).
		Where("project_id = ? AND lower(model) = lower(?) AND id <> ?", projectID, model, except).Count(&count).Error
	return count > 0, err
}

func duplicatePrice(err error, model string) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: %s already has a price", ErrInvalidRequest, model)
}

func notFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

func ptr(value float64) *float64 {
	return &value
}
