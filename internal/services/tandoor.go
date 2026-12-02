package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

// Tandoor bounds ported from src/ilnmors_mcp/services/tandoor.py.
const (
	tandoorMaxName             = 128
	tandoorMaxDescription      = 512
	tandoorMaxNote             = 4000
	tandoorMaxSteps            = 50
	tandoorMaxStepText         = 5000
	tandoorMaxIngredients      = 200
	tandoorMaxIngredientNote   = 256
	tandoorMaxAmount           = 1_000_000_000.0
	tandoorMaxImportKeywords   = 50
	tandoorMaxImportProperties = 50
	tandoorMaxImportDuplicates = 20
	tandoorImageTransferMax    = int64(32 * 1024 * 1024)
)

var (
	tandoorImageMIMETypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}
	tandoorImageExtByType = map[string]string{
		"image/jpeg": ".jpg",
		"image/png":  ".png",
		"image/gif":  ".gif",
		"image/webp": ".webp",
	}
	tandoorContentTypeByExt = map[string]string{
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".gif":  "image/gif",
		".webp": "image/webp",
	}
)

var _ ServiceRegistrar = RegisterTandoor

type tandoorAdapter struct {
	cfg    *config.AppConfig
	creds  store.CredentialStore
	client *http.Client
	base   string
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

func tandoorRows(payload any) []map[string]any {
	rows := []map[string]any{}
	if array, ok := ArrayValue(payload); ok {
		for _, item := range array {
			if object, ok := ObjectValue(item); ok {
				rows = append(rows, object)
			}
		}
		return rows
	}
	if object, ok := ObjectValue(payload); ok {
		if array, ok := ArrayValue(object["results"]); ok {
			for _, item := range array {
				if row, ok := ObjectValue(item); ok {
					rows = append(rows, row)
				}
			}
		}
	}
	return rows
}

func tandoorPageMetadata(payload any, page, pageSize int) map[string]any {
	rows := tandoorRows(payload)
	var total any
	object, isObject := ObjectValue(payload)
	if isObject {
		total = object["count"]
	} else {
		total = len(rows)
	}
	var nextPage any
	if isObject && Truthy(object["next"]) {
		nextPage = page + 1
		if parsed, err := url.Parse(PyString(object["next"])); err == nil {
			if values, err := url.ParseQuery(parsed.RawQuery); err == nil {
				if pages := values["page"]; len(pages) > 0 {
					if number, err := strconv.Atoi(pages[0]); err == nil {
						nextPage = number
					}
				}
			}
		}
	}
	return map[string]any{"page": page, "page_size": pageSize, "total": total, "next_page": nextPage}
}

func (a *tandoorAdapter) token(ctx context.Context) (string, error) {
	creds, err := ResolveUserCreds(ctx, a.cfg, a.creds, "tandoor")
	if err != nil {
		return "", err
	}
	token := CredValue(creds, "token")
	if token == "" {
		email, _ := RequireUserEmail(ctx, a.cfg)
		return "", &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Tandoor is not configured for user %s.", email)}
	}
	return token, nil
}

func tandoorReadHeaders(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/json"}}
}

func tandoorWriteHeaders(token string) http.Header {
	return http.Header{
		"Authorization": {"Bearer " + token},
		"Accept":        {"application/json"},
		"Content-Type":  {"application/json"},
	}
}

func (a *tandoorAdapter) request(ctx context.Context, token, method, target string, query url.Values, body any, write bool) (*HTTPResponse, error) {
	headers := tandoorReadHeaders(token)
	if write {
		headers = tandoorWriteHeaders(token)
	}
	response, err := DoRequest(ctx, a.cfg, a.client, RequestOptions{
		Method: method, BaseURL: a.base, Path: target, Query: query, Headers: headers, JSONBody: body, NoRedirect: true,
	})
	if err != nil {
		return nil, err
	}
	if write {
		if err := tandoorWriteError(response); err != nil {
			return nil, err
		}
		return response, nil
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, &RuntimeError{Message: fmt.Sprintf("HTTP %d redirect refused", response.StatusCode)}
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return response, nil
}

func tandoorBodyMessage(response *HTTPResponse) string {
	payload, err := response.JSON()
	if err != nil {
		return tandoorTruncateRunes(strings.TrimSpace(string(response.Body)), 300)
	}
	if object, ok := ObjectValue(payload); ok {
		detail := FirstTruthy(object["detail"], object["message"], object["error"])
		if Truthy(detail) {
			return tandoorTruncateRunes(PyString(detail), 300)
		}
	}
	if array, ok := ArrayValue(payload); ok {
		return tandoorTruncateRunes(PyString(array), 300)
	}
	return ""
}

func tandoorWriteError(response *HTTPResponse) error {
	if response.StatusCode < 300 {
		return nil
	}
	if response.StatusCode < 400 {
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d redirect refused", response.StatusCode)}
	}
	detail := tandoorBodyMessage(response)
	if response.StatusCode >= 400 {
		if response.StatusCode == 409 || response.StatusCode == 412 {
			if detail == "" {
				detail = "conflict"
			}
			return &RuntimeError{Message: fmt.Sprintf("HTTP %d conflict: %s", response.StatusCode, detail)}
		}
		if detail != "" {
			return &RuntimeError{Message: fmt.Sprintf("HTTP %d: %s", response.StatusCode, detail)}
		}
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d", response.StatusCode)}
	}
	return response.EnsureSuccess()
}

func tandoorJSONBody(response *HTTPResponse) (any, error) {
	if response.StatusCode == 204 || len(response.Body) == 0 {
		return map[string]any{}, nil
	}
	return response.JSON()
}

func tandoorTruncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func tandoorPathID(value any, field string) (int, error) {
	if _, isBool := value.(bool); isBool {
		return 0, NewValueError("%s must be a positive integer", field)
	}
	number, ok := IntValue(value)
	if !ok || number <= 0 {
		return 0, NewValueError("%s must be a positive integer", field)
	}
	return number, nil
}

func tandoorRequireText(value, field string, maxLen int) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", NewValueError("%s is required", field)
	}
	if RuneLen(text) > maxLen {
		return "", NewValueError("%s must be at most %d characters", field, maxLen)
	}
	return text, nil
}

func tandoorOptionalText(value *string, field string, maxLen int) (string, error) {
	if value == nil {
		return "", nil
	}
	text := strings.TrimSpace(*value)
	if RuneLen(text) > maxLen {
		return "", NewValueError("%s must be at most %d characters", field, maxLen)
	}
	return text, nil
}

func tandoorBoundedInt(value int, field string, minimum, maximum int) (int, error) {
	number, ok := IntValue(value)
	if !ok {
		return 0, NewValueError("%s must be an integer", field)
	}
	if number < minimum || number > maximum {
		return 0, NewValueError("%s must be between %d and %d", field, minimum, maximum)
	}
	return number, nil
}

func tandoorPositiveAmount(value float64) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0, NewValueError("amount must be a positive number")
	}
	return value, nil
}

func tandoorAmountValue(value float64, field string) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > tandoorMaxAmount {
		return 0, NewValueError("%s must be a number between 0 and %s", field, strconv.FormatFloat(tandoorMaxAmount, 'g', -1, 64))
	}
	return value, nil
}

func tandoorRecipeSummary(recipe map[string]any) map[string]any {
	return map[string]any{
		"id": recipe["id"], "name": recipe["name"], "description": recipe["description"],
		"servings": recipe["servings"], "working_time": recipe["working_time"], "waiting_time": recipe["waiting_time"],
	}
}

func tandoorMealplanSummary(plan map[string]any) map[string]any {
	var mealType any
	if object, ok := ObjectValue(plan["meal_type"]); ok {
		mealType = object["name"]
	} else {
		mealType = plan["meal_type_name"]
	}
	var recipe any
	if object, ok := ObjectValue(plan["recipe"]); ok {
		recipe = object["name"]
	} else {
		recipe = plan["recipe_name"]
	}
	return map[string]any{
		"id": plan["id"], "from_date": plan["from_date"], "to_date": plan["to_date"],
		"meal_type": mealType, "recipe": recipe, "title": plan["title"], "note": plan["note"],
		"servings": plan["servings"],
	}
}

func tandoorShoppingSummary(entry map[string]any) map[string]any {
	var food, unit any
	if object, ok := ObjectValue(entry["food"]); ok {
		food = object["name"]
	}
	if object, ok := ObjectValue(entry["unit"]); ok {
		unit = object["name"]
	}
	return map[string]any{
		"id": entry["id"], "food": food, "amount": entry["amount"], "unit": unit, "checked": entry["checked"],
	}
}

// ---------------------------------------------------------------------------
// Nested structured steps
// ---------------------------------------------------------------------------

type tandoorIngredientInput struct {
	present  map[string]bool
	id       *int
	food     *string
	unit     *string
	amount   *float64
	note     *string
	noAmount *bool
	isHeader *bool
}

type tandoorStepInput struct {
	present        map[string]bool
	id             *int
	name           *string
	instruction    *string
	time           *int
	showAsHeader   *bool
	ingredients    []*tandoorIngredientInput
	ingredientsSet bool
}

func tandoorStringValue(raw any, field string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	text, ok := ValueString(raw)
	if !ok {
		return nil, NewValueError("Input should be a valid string")
	}
	return &text, nil
}

func tandoorIntValue(raw any) (*int, error) {
	if raw == nil {
		return nil, nil
	}
	if _, isBool := raw.(bool); isBool {
		return nil, NewValueError("Input should be a valid integer")
	}
	number, ok := IntValue(raw)
	if !ok {
		return nil, NewValueError("Input should be a valid integer")
	}
	return &number, nil
}

func tandoorFloatPointer(raw any) (*float64, error) {
	if raw == nil {
		return nil, nil
	}
	number, ok := FloatValue(raw)
	if !ok {
		return nil, NewValueError("Input should be a valid number")
	}
	return &number, nil
}

func tandoorBoolPointer(raw any) (*bool, error) {
	if raw == nil {
		return nil, nil
	}
	flag, ok := BoolValue(raw)
	if !ok {
		return nil, NewValueError("Input should be a valid boolean")
	}
	return &flag, nil
}

func tandoorParseIngredient(raw any) (*tandoorIngredientInput, error) {
	object, ok := ObjectValue(raw)
	if !ok {
		return nil, NewValueError("Input should be a valid dictionary")
	}
	item := &tandoorIngredientInput{present: map[string]bool{}}
	var err error
	for key, value := range object {
		item.present[key] = true
		switch key {
		case "id":
			item.id, err = tandoorIntValue(value)
		case "food":
			item.food, err = tandoorStringValue(value, key)
		case "unit":
			item.unit, err = tandoorStringValue(value, key)
		case "amount":
			item.amount, err = tandoorFloatPointer(value)
		case "note":
			item.note, err = tandoorStringValue(value, key)
		case "no_amount":
			item.noAmount, err = tandoorBoolPointer(value)
		case "is_header":
			item.isHeader, err = tandoorBoolPointer(value)
		default:
			return nil, NewValueError("Extra inputs are not permitted")
		}
		if err != nil {
			return nil, err
		}
	}
	return item, nil
}

func tandoorParseStep(raw any) (*tandoorStepInput, error) {
	object, ok := ObjectValue(raw)
	if !ok {
		return nil, NewValueError("Input should be a valid dictionary")
	}
	step := &tandoorStepInput{present: map[string]bool{}}
	var err error
	for key, value := range object {
		step.present[key] = true
		switch key {
		case "id":
			step.id, err = tandoorIntValue(value)
		case "name":
			step.name, err = tandoorStringValue(value, key)
		case "instruction":
			step.instruction, err = tandoorStringValue(value, key)
		case "time":
			step.time, err = tandoorIntValue(value)
		case "show_as_header":
			step.showAsHeader, err = tandoorBoolPointer(value)
		case "ingredients":
			if value == nil {
				continue
			}
			array, ok := ArrayValue(value)
			if !ok {
				return nil, NewValueError("Input should be a valid list")
			}
			step.ingredientsSet = true
			for _, entry := range array {
				parsed, parseErr := tandoorParseIngredient(entry)
				if parseErr != nil {
					return nil, parseErr
				}
				step.ingredients = append(step.ingredients, parsed)
			}
		default:
			return nil, NewValueError("Extra inputs are not permitted")
		}
		if err != nil {
			return nil, err
		}
	}
	return step, nil
}

func tandoorParseSteps(value any) ([]*tandoorStepInput, bool, error) {
	if value == nil {
		return nil, false, nil
	}
	array, ok := ArrayValue(value)
	if !ok {
		if direct, directOK := value.([]map[string]any); directOK {
			array = make([]any, 0, len(direct))
			for _, item := range direct {
				array = append(array, item)
			}
		} else {
			return nil, false, NewValueError("Input should be a valid list")
		}
	}
	steps := make([]*tandoorStepInput, 0, len(array))
	for _, raw := range array {
		step, err := tandoorParseStep(raw)
		if err != nil {
			return nil, true, err
		}
		steps = append(steps, step)
	}
	return steps, true, nil
}

func tandoorPlainSteps(steps []string) ([]any, error) {
	if len(steps) > tandoorMaxSteps {
		return nil, NewValueError("steps must contain at most %d items", tandoorMaxSteps)
	}
	payload := make([]any, 0, len(steps))
	for index, instruction := range steps {
		text, err := tandoorRequireText(instruction, "step instruction", tandoorMaxStepText)
		if err != nil {
			return nil, err
		}
		payload = append(payload, map[string]any{"name": "", "instruction": text, "order": index, "ingredients": []any{}})
	}
	return payload, nil
}

func tandoorExistingSteps(recipe any) map[int]map[int]bool {
	mapping := map[int]map[int]bool{}
	object, ok := ObjectValue(recipe)
	if !ok {
		return mapping
	}
	steps, _ := ArrayValue(object["steps"])
	for _, rawStep := range steps {
		step, ok := ObjectValue(rawStep)
		if !ok || step["id"] == nil {
			continue
		}
		stepID, ok := IntValue(step["id"])
		if !ok {
			continue
		}
		ids := map[int]bool{}
		ingredients, _ := ArrayValue(step["ingredients"])
		for _, rawIngredient := range ingredients {
			ingredient, ok := ObjectValue(rawIngredient)
			if !ok || ingredient["id"] == nil {
				continue
			}
			if ingredientID, ok := IntValue(ingredient["id"]); ok {
				ids[ingredientID] = true
			}
		}
		mapping[stepID] = ids
	}
	return mapping
}

func tandoorIngredientEntry(item *tandoorIngredientInput, order int, stepLabel string, existingIDs map[int]bool, seenIDs map[int]bool, creating bool) (map[string]any, error) {
	supplied := item.present
	var ingredientID *int
	if item.id != nil {
		if creating {
			return nil, NewValueError("ingredient id is not allowed when creating a recipe")
		}
		number, err := tandoorPathID(*item.id, stepLabel+" ingredient id")
		if err != nil {
			return nil, err
		}
		ingredientID = &number
		if existingIDs == nil || !existingIDs[number] {
			return nil, NewValueError("ingredient id %d does not belong to %s", number, stepLabel)
		}
		if seenIDs[number] {
			return nil, NewValueError("duplicate ingredient id %d in %s", number, stepLabel)
		}
		seenIDs[number] = true
	}
	isNew := ingredientID == nil
	header := false
	if supplied["is_header"] && item.isHeader != nil {
		header = *item.isHeader
	}
	entry := map[string]any{"order": order}
	if ingredientID != nil {
		entry["id"] = *ingredientID
	}
	if supplied["food"] {
		if item.food == nil {
			entry["food"] = nil
		} else {
			text, err := tandoorRequireText(*item.food, "ingredient food", tandoorMaxName)
			if err != nil {
				return nil, err
			}
			entry["food"] = map[string]any{"name": text}
		}
	} else if isNew {
		entry["food"] = nil
	}
	if supplied["unit"] {
		if item.unit == nil {
			entry["unit"] = nil
		} else {
			text, err := tandoorRequireText(*item.unit, "ingredient unit", tandoorMaxName)
			if err != nil {
				return nil, err
			}
			entry["unit"] = map[string]any{"name": text}
		}
	} else if isNew {
		entry["unit"] = nil
	}
	if supplied["amount"] {
		if item.amount == nil {
			return nil, NewValueError("ingredient amount must be a number between 0 and %s", strconv.FormatFloat(tandoorMaxAmount, 'g', -1, 64))
		}
		amount, err := tandoorAmountValue(*item.amount, "ingredient amount")
		if err != nil {
			return nil, err
		}
		entry["amount"] = amount
	} else if isNew {
		if header || (item.noAmount != nil && *item.noAmount) {
			entry["amount"] = 0
		} else {
			return nil, NewValueError("%s ingredient amount is required for a new ingredient", stepLabel)
		}
	}
	if supplied["note"] {
		text, err := tandoorOptionalText(item.note, "ingredient note", tandoorMaxIngredientNote)
		if err != nil {
			return nil, err
		}
		entry["note"] = text
	}
	if supplied["no_amount"] {
		entry["no_amount"] = item.noAmount != nil && *item.noAmount
	}
	if supplied["is_header"] {
		entry["is_header"] = item.isHeader != nil && *item.isHeader
	}
	if isNew {
		if header {
			if entry["food"] != nil {
				return nil, NewValueError("%s header ingredient cannot have food", stepLabel)
			}
			if entry["unit"] != nil {
				return nil, NewValueError("%s header ingredient cannot have unit", stepLabel)
			}
			if supplied["amount"] && entry["amount"] != 0 {
				return nil, NewValueError("%s header ingredient amount must be 0", stepLabel)
			}
		} else if entry["food"] == nil {
			return nil, NewValueError("%s ingredient food is required", stepLabel)
		}
	}
	return entry, nil
}

func tandoorStructuredSteps(steps []*tandoorStepInput, creating bool, existing map[int]map[int]bool) ([]any, error) {
	if len(steps) > tandoorMaxSteps {
		return nil, NewValueError("structured_steps must contain at most %d items", tandoorMaxSteps)
	}
	payload := make([]any, 0, len(steps))
	seenStepIDs := map[int]bool{}
	for index, step := range steps {
		supplied := step.present
		entry := map[string]any{"order": index}
		var stepID *int
		if step.id != nil {
			if creating {
				return nil, NewValueError("step id is not allowed when creating a recipe")
			}
			number, err := tandoorPathID(*step.id, "step id")
			if err != nil {
				return nil, err
			}
			stepID = &number
			if existing == nil || existing[number] == nil {
				return nil, NewValueError("step id %d does not belong to this recipe", number)
			}
			if seenStepIDs[number] {
				return nil, NewValueError("duplicate step id %d", number)
			}
			seenStepIDs[number] = true
			entry["id"] = number
		}
		label := fmt.Sprintf("step %d", index+1)
		if stepID != nil {
			label = fmt.Sprintf("step id %d", *stepID)
		}
		if supplied["name"] {
			text, err := tandoorOptionalText(step.name, "step name", tandoorMaxName)
			if err != nil {
				return nil, err
			}
			entry["name"] = text
		}
		if supplied["instruction"] {
			text, err := tandoorOptionalText(step.instruction, "step instruction", tandoorMaxStepText)
			if err != nil {
				return nil, err
			}
			entry["instruction"] = text
		}
		if supplied["time"] {
			if step.time == nil {
				return nil, NewValueError("step time must be an integer")
			}
			number, err := tandoorBoundedInt(*step.time, "step time", 0, 100_000)
			if err != nil {
				return nil, err
			}
			entry["time"] = number
		}
		if supplied["show_as_header"] {
			entry["show_as_header"] = step.showAsHeader != nil && *step.showAsHeader
		}
		if !step.ingredientsSet {
			if stepID == nil {
				entry["ingredients"] = []any{}
			}
		} else {
			if len(step.ingredients) > tandoorMaxIngredients {
				return nil, NewValueError("%s must contain at most %d ingredients", label, tandoorMaxIngredients)
			}
			if stepID == nil {
				for _, item := range step.ingredients {
					if item.id != nil {
						if creating {
							return nil, NewValueError("ingredient id is not allowed when creating a recipe")
						}
						return nil, NewValueError("%s ingredient id requires an existing step id", label)
					}
				}
			}
			var existingIDs map[int]bool
			if existing != nil && stepID != nil {
				existingIDs = existing[*stepID]
			}
			seenIngredientIDs := map[int]bool{}
			ingredients := make([]any, 0, len(step.ingredients))
			for ingredientOrder, item := range step.ingredients {
				built, err := tandoorIngredientEntry(item, ingredientOrder, label, existingIDs, seenIngredientIDs, creating)
				if err != nil {
					return nil, err
				}
				ingredients = append(ingredients, built)
			}
			entry["ingredients"] = ingredients
		}
		if stepID == nil && !Truthy(entry["name"]) && !Truthy(entry["instruction"]) {
			return nil, NewValueError("%s needs a name or instruction", label)
		}
		payload = append(payload, entry)
	}
	return payload, nil
}

func tandoorImportURL(value string) (string, error) {
	text, err := tandoorRequireText(value, "url", 4096)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(text)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", NewValueError("url must be an absolute http(s) URL")
	}
	return text, nil
}

func tandoorImportRecipePayload(parsed any, sourceURL string) (map[string]any, error) {
	recipe, ok := ObjectValue(parsed)
	if !ok {
		return nil, NewValueError("Tandoor returned no parsable recipe for that URL")
	}
	name := strings.TrimSpace(tandoorPyStringValue(recipe["name"]))
	if name == "" {
		return nil, NewValueError("Tandoor's scraper returned no recipe name")
	}
	servingsNumber := 1
	if raw := recipe["servings"]; raw != nil {
		if number, integral := IntegralValue(raw); integral {
			servingsNumber = int(number)
		} else if number, ok := IntValue(raw); ok {
			servingsNumber = number
		}
	}
	if servingsNumber < 1 {
		servingsNumber = 1
	}
	if servingsNumber > 1000 {
		servingsNumber = 1000
	}
	description := tandoorTruncateRunes(strings.TrimSpace(tandoorPyStringValue(recipe["description"])), tandoorMaxDescription)
	source := strings.TrimSpace(tandoorPyStringValue(recipe["source_url"]))
	if source == "" {
		source = sourceURL
	}
	source = tandoorTruncateRunes(source, 1024)
	payload := map[string]any{
		"name":        tandoorTruncateRunes(name, tandoorMaxName),
		"description": description,
		"servings":    servingsNumber,
		"source_url":  source,
		"steps":       []any{},
	}
	if working, ok := IntegralValue(recipe["working_time"]); ok && working > 0 {
		if working > 100_000 {
			working = 100_000
		}
		payload["working_time"] = working
	}
	if waiting, ok := IntegralValue(recipe["waiting_time"]); ok && waiting > 0 {
		if waiting > 100_000 {
			waiting = 100_000
		}
		payload["waiting_time"] = waiting
	}
	if text := strings.TrimSpace(tandoorPyStringValue(recipe["servings_text"])); text != "" {
		payload["servings_text"] = tandoorTruncateRunes(text, 32)
	}
	if internal, ok := BoolValue(recipe["internal"]); ok {
		payload["internal"] = internal
	}
	steps := []any{}
	rawSteps, _ := ArrayValue(recipe["steps"])
	index := 0
	for _, rawStep := range rawSteps {
		step, ok := ObjectValue(rawStep)
		if !ok {
			continue
		}
		if index >= tandoorMaxSteps {
			break
		}
		entry := map[string]any{
			"name":        tandoorTruncateRunes(strings.TrimSpace(tandoorPyStringValue(step["name"])), tandoorMaxName),
			"instruction": tandoorPyStringValue(step["instruction"]),
			"order":       index,
			"ingredients": []any{},
		}
		if rawIngredients, ok := ArrayValue(step["ingredients"]); ok {
			ingredients := []any{}
			for _, item := range rawIngredients {
				if len(ingredients) >= tandoorMaxIngredients {
					break
				}
				ingredient, ok := ObjectValue(item)
				if !ok {
					continue
				}
				food, _ := ObjectValue(ingredient["food"])
				if strings.TrimSpace(tandoorPyStringValue(food["name"])) != "" {
					ingredients = append(ingredients, ingredient)
				}
			}
			entry["ingredients"] = ingredients
		}
		if Truthy(entry["name"]) || Truthy(entry["instruction"]) || Truthy(entry["ingredients"]) {
			steps = append(steps, entry)
		}
		index++
	}
	payload["steps"] = steps
	if keywords := tandoorDictList(recipe["keywords"], tandoorMaxImportKeywords); len(keywords) > 0 {
		payload["keywords"] = keywords
	}
	if properties := tandoorDictList(recipe["properties"], tandoorMaxImportProperties); len(properties) > 0 {
		payload["properties"] = properties
	}
	return payload, nil
}

func tandoorPyStringValue(value any) string {
	if value == nil {
		return ""
	}
	return PyString(value)
}

func tandoorDictList(value any, limit int) []any {
	array, _ := ArrayValue(value)
	out := []any{}
	for _, item := range array {
		if len(out) >= limit {
			break
		}
		if _, ok := ObjectValue(item); ok {
			out = append(out, item)
		}
	}
	return out
}

func tandoorShoppingPage(ctx context.Context, a *tandoorAdapter, token string, checked *bool, limit, page int, mealplanID *int) (any, error) {
	page = max(1, page)
	pageSize := min(max(1, limit), 200)
	query := url.Values{}
	query.Set("page", strconv.Itoa(page))
	query.Set("page_size", strconv.Itoa(pageSize))
	if mealplanID != nil {
		id, err := tandoorPathID(*mealplanID, "mealplan_id")
		if err != nil {
			return nil, err
		}
		query.Set("mealplan", strconv.Itoa(id))
	}
	response, err := a.request(ctx, token, http.MethodGet, "/api/shopping-list-entry/", query, nil, false)
	if err != nil {
		return nil, err
	}
	payload, err := response.JSON()
	if err != nil {
		return nil, err
	}
	rows := tandoorRows(payload)
	items := []any{}
	for _, row := range rows {
		if checked != nil {
			value, ok := BoolValue(row["checked"])
			if !ok || value != *checked {
				continue
			}
		}
		items = append(items, tandoorShoppingSummary(row))
	}
	result := map[string]any{
		"count": len(items), "items": items,
		"checked": checked, "checked_filter_scope": nil, "unfiltered_page_count": len(rows),
		"total_scope": "before_checked_filter",
	}
	if checked != nil {
		result["checked_filter_scope"] = "page"
	}
	for key, value := range tandoorPageMetadata(payload, page, pageSize) {
		result[key] = value
	}
	if mealplanID != nil {
		result["mealplan_id"] = *mealplanID
	}
	return result, nil
}

func tandoorLookupName(ctx context.Context, a *tandoorAdapter, token, target, label string) (string, error) {
	response, err := a.request(ctx, token, http.MethodGet, target, nil, nil, false)
	if err != nil {
		return "", err
	}
	payload, err := response.JSON()
	if err != nil {
		return "", err
	}
	object, _ := ObjectValue(payload)
	name := strings.TrimSpace(tandoorPyStringValue(object["name"]))
	if name == "" {
		return "", &RuntimeError{Message: fmt.Sprintf("%s name not found", label)}
	}
	return name, nil
}

// ---------------------------------------------------------------------------
// Registration
// ---------------------------------------------------------------------------

// RegisterTandoor registers the per-user Tandoor adapter for /mcp/home.
func RegisterTandoor(cat *catalog.Catalog, cfg *config.AppConfig, creds store.CredentialStore, client *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("tandoor", "Tandoor", "token")
	if ServiceBaseURL(cfg, "tandoor") == "" || !HasAnyUserFor(cfg, creds, "tandoor", "token") {
		return cat
	}
	a := &tandoorAdapter{cfg: cfg, creds: creds, client: client, base: ServiceBaseURL(cfg, "tandoor")}
	maxChars := MaxChars(cfg)

	wrap := func(prefix string, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.HandlerFunc {
		return func(ctx context.Context, args map[string]any) (any, error) {
			token, err := a.token(ctx)
			if err != nil {
				return nil, err
			}
			result, err := run(ctx, token, args)
			if err != nil {
				var valueErr *ValueError
				if errors.As(err, &valueErr) {
					return prefix + ": " + err.Error(), nil
				}
				return prefix + ": " + limits.SanitizeError(err, token), nil
			}
			if text, ok := result.(string); ok {
				return text, nil
			}
			return FormatJSON(result, maxChars), nil
		}
	}

	tools := []catalog.ToolDef{
		Tool("tandoor_recipes_search", "Search Tandoor recipes visible to the logged-in user by name, ingredient, or keyword (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"query": PropStringDefault("Search text matched against the recipe name, ingredients and keywords.", ""),
				"limit": PropIntDefault("Page size (1..100).", 15),
				"page":  PropIntDefault("One-based page number.", 1),
			}),
			wrap("Error searching Tandoor recipes", func(ctx context.Context, token string, args map[string]any) (any, error) {
				query, err := StringArg(args, "query", "")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 15)
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				page = max(1, page)
				pageSize := max(1, min(limit, 100))
				values := url.Values{}
				values.Set("page_size", strconv.Itoa(pageSize))
				values.Set("page", strconv.Itoa(page))
				if trimmed := strings.TrimSpace(query); trimmed != "" {
					values.Set("query", trimmed)
				}
				response, err := a.request(ctx, token, http.MethodGet, "/api/recipe/", values, nil, false)
				if err != nil {
					return nil, err
				}
				payload, err := response.JSON()
				if err != nil {
					return nil, err
				}
				recipes := []any{}
				for _, row := range tandoorRows(payload) {
					keywords := []any{}
					if array, ok := ArrayValue(row["keywords"]); ok {
						for _, keyword := range array {
							if object, ok := ObjectValue(keyword); ok {
								keywords = append(keywords, object["name"])
							}
						}
					}
					recipes = append(recipes, map[string]any{
						"id": row["id"], "name": row["name"], "description": row["description"], "rating": row["rating"],
						"working_time": row["working_time"], "waiting_time": row["waiting_time"], "keywords": keywords,
					})
				}
				result := map[string]any{"count": len(recipes), "recipes": recipes}
				for key, value := range tandoorPageMetadata(payload, page, pageSize) {
					result[key] = value
				}
				return result, nil
			})),
		Tool("tandoor_recipe_get", "Get ingredients and steps for a Tandoor recipe visible to the logged-in user (read-only).",
			true, false, true, true,
			SchemaObject([]string{"recipe_id"}, map[string]any{
				"recipe_id": PropInt("Tandoor recipe id."),
			}),
			wrap("Error reading Tandoor recipe", func(ctx context.Context, token string, args map[string]any) (any, error) {
				recipeID, present, err := IntArgPresent(args, "recipe_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("recipe_id is required")
				}
				id, err := tandoorPathID(recipeID, "recipe_id")
				if err != nil {
					return nil, err
				}
				response, err := a.request(ctx, token, http.MethodGet, fmt.Sprintf("/api/recipe/%d/", id), nil, nil, false)
				if err != nil {
					return nil, err
				}
				payload, err := response.JSON()
				if err != nil {
					return nil, err
				}
				recipe, _ := ObjectValue(payload)
				steps := []any{}
				if array, ok := ArrayValue(recipe["steps"]); ok {
					for _, rawStep := range array {
						step, ok := ObjectValue(rawStep)
						if !ok {
							continue
						}
						ingredients := []any{}
						if list, ok := ArrayValue(step["ingredients"]); ok {
							for _, rawIngredient := range list {
								ingredient, ok := ObjectValue(rawIngredient)
								if !ok {
									continue
								}
								var food, unit any
								if object, ok := ObjectValue(ingredient["food"]); ok {
									food = object["name"]
								}
								if object, ok := ObjectValue(ingredient["unit"]); ok {
									unit = object["name"]
								}
								ingredients = append(ingredients, map[string]any{
									"id": ingredient["id"], "food": food, "amount": ingredient["amount"], "unit": unit,
									"note": ingredient["note"], "no_amount": ingredient["no_amount"], "is_header": ingredient["is_header"],
								})
							}
						}
						steps = append(steps, map[string]any{
							"id": step["id"], "name": step["name"], "instruction": step["instruction"], "time": step["time"],
							"show_as_header": step["show_as_header"], "ingredients": ingredients,
						})
					}
				}
				return map[string]any{"id": recipe["id"], "name": recipe["name"], "servings": recipe["servings"], "steps": steps}, nil
			})),
		Tool("tandoor_foods_search", "Find Tandoor foods visible to the logged-in user by name (read-only). Use the returned exact names as recipe ingredient \"food\" values.",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"query": PropStringDefault("Search text matched against food names.", ""),
				"limit": PropIntDefault("Page size (1..200).", 15),
				"page":  PropIntDefault("One-based page number.", 1),
			}),
			wrap("Error searching Tandoor foods", func(ctx context.Context, token string, args map[string]any) (any, error) {
				query, err := StringArg(args, "query", "")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 15)
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				page = max(1, page)
				pageSize := max(1, min(limit, 200))
				values := url.Values{}
				values.Set("page_size", strconv.Itoa(pageSize))
				values.Set("page", strconv.Itoa(page))
				values.Set("simple", "true")
				if trimmed := strings.TrimSpace(query); trimmed != "" {
					values.Set("query", trimmed)
				}
				return tandoorLookupList(ctx, a, token, "/api/food/", values, "foods", page, pageSize)
			})),
		Tool("tandoor_units_search", "Find Tandoor units visible to the logged-in user by name (read-only). Use the returned exact names as recipe ingredient \"unit\" values.",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"query": PropStringDefault("Search text matched against unit names.", ""),
				"limit": PropIntDefault("Page size (1..200).", 15),
				"page":  PropIntDefault("One-based page number.", 1),
			}),
			wrap("Error searching Tandoor units", func(ctx context.Context, token string, args map[string]any) (any, error) {
				query, err := StringArg(args, "query", "")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 15)
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				page = max(1, page)
				pageSize := max(1, min(limit, 200))
				values := url.Values{}
				values.Set("page_size", strconv.Itoa(pageSize))
				values.Set("page", strconv.Itoa(page))
				if trimmed := strings.TrimSpace(query); trimmed != "" {
					values.Set("query", trimmed)
				}
				return tandoorLookupList(ctx, a, token, "/api/unit/", values, "units", page, pageSize)
			})),
		Tool("tandoor_mealplans_list", "List Tandoor meal plan entries visible to the logged-in user (default: today + 7 days, read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"from_date": PropStringDefault("Inclusive start date (YYYY-MM-DD); defaults to today (UTC).", ""),
				"to_date":   PropStringDefault("Inclusive end date (YYYY-MM-DD); defaults to today + 7 days.", ""),
				"limit":     PropIntDefault("Page size (1..200).", 50),
				"page":      PropIntDefault("One-based page number.", 1),
			}),
			wrap("Error querying Tandoor meal plan", func(ctx context.Context, token string, args map[string]any) (any, error) {
				fromDate, err := StringArg(args, "from_date", "")
				if err != nil {
					return nil, err
				}
				toDate, err := StringArg(args, "to_date", "")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 50)
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				page = max(1, page)
				pageSize := max(1, min(limit, 200))
				today := time.Now().UTC()
				values := url.Values{}
				values.Set("page", strconv.Itoa(page))
				values.Set("page_size", strconv.Itoa(pageSize))
				if trimmed := strings.TrimSpace(fromDate); trimmed != "" {
					values.Set("from_date", trimmed)
				} else {
					values.Set("from_date", today.Format("2006-01-02"))
				}
				if trimmed := strings.TrimSpace(toDate); trimmed != "" {
					values.Set("to_date", trimmed)
				} else {
					values.Set("to_date", today.AddDate(0, 0, 7).Format("2006-01-02"))
				}
				response, err := a.request(ctx, token, http.MethodGet, "/api/meal-plan/", values, nil, false)
				if err != nil {
					return nil, err
				}
				payload, err := response.JSON()
				if err != nil {
					return nil, err
				}
				plans := []any{}
				for _, row := range tandoorRows(payload) {
					var mealType, recipe any
					if object, ok := ObjectValue(row["meal_type"]); ok {
						mealType = object["name"]
					}
					if object, ok := ObjectValue(row["recipe"]); ok {
						recipe = object["name"]
					}
					plans = append(plans, map[string]any{
						"id": row["id"], "from_date": row["from_date"], "to_date": row["to_date"],
						"meal_type": mealType, "recipe": recipe, "title": row["title"], "note": row["note"],
					})
				}
				result := map[string]any{"count": len(plans), "meal_plan": plans}
				for key, value := range tandoorPageMetadata(payload, page, pageSize) {
					result[key] = value
				}
				return result, nil
			})),
		Tool("tandoor_shopping_entries_list", "Read a shopping page. checked filters this page only; total is unfiltered. Continue with next_page even when no items match. Use checked=null for all states.",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"checked": map[string]any{"type": []string{"boolean", "null"}, "default": false, "description": "Filter to checked/unchecked entries; null keeps every state."},
				"limit":   PropIntDefault("Page size (1..200).", 100),
				"page":    PropIntDefault("One-based page number.", 1),
			}),
			wrap("Error querying Tandoor shopping list", func(ctx context.Context, token string, args map[string]any) (any, error) {
				checked, checkedPresent, err := BoolArgPresent(args, "checked")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 100)
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				var filter *bool
				raw, keyPresent := args["checked"]
				if checkedPresent {
					filter = &checked
				} else if !keyPresent {
					def := false
					filter = &def
				} else if raw != nil {
					filter = &checked
				}
				return tandoorShoppingPage(ctx, a, token, filter, limit, page, nil)
			})),
		Tool("tandoor_mealplan_shopping_entries_list", "Read existing shopping entries linked to one meal plan using the native filter. checked filters this page only; total is before that filter.",
			true, false, true, true,
			SchemaObject([]string{"mealplan_id"}, map[string]any{
				"mealplan_id": PropInt("Meal plan id whose linked shopping entries to read."),
				"checked":     PropBoolNull("Filter to checked/unchecked entries; null keeps every state."),
				"limit":       PropIntDefault("Page size (1..200).", 100),
				"page":        PropIntDefault("One-based page number.", 1),
			}),
			wrap("Error querying Tandoor shopping list", func(ctx context.Context, token string, args map[string]any) (any, error) {
				rawID, present, err := IntArgPresent(args, "mealplan_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("mealplan_id is required")
				}
				checked, checkedPresent, err := BoolArgPresent(args, "checked")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 100)
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				var filter *bool
				if checkedPresent {
					filter = &checked
				}
				return tandoorShoppingPage(ctx, a, token, filter, limit, page, &rawID)
			})),
		Tool("tandoor_mealplan_get", "Get one Tandoor meal plan entry visible to the logged-in user (read-only).",
			true, false, true, true,
			SchemaObject([]string{"mealplan_id"}, map[string]any{
				"mealplan_id": PropInt("Tandoor meal plan id."),
			}),
			wrap("Error reading Tandoor meal plan", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "mealplan_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("mealplan_id is required")
				}
				planID, err := tandoorPathID(raw, "mealplan_id")
				if err != nil {
					return "Error reading Tandoor meal plan: " + err.Error(), nil
				}
				response, err := a.request(ctx, token, http.MethodGet, fmt.Sprintf("/api/meal-plan/%d/", planID), nil, nil, false)
				if err != nil {
					return nil, err
				}
				payload, err := response.JSON()
				if err != nil {
					return nil, err
				}
				plan, _ := ObjectValue(payload)
				return tandoorMealplanSummary(plan), nil
			})),
		Tool("tandoor_shopping_entry_get", "Get one Tandoor shopping list entry for the logged-in user (read-only).",
			true, false, true, true,
			SchemaObject([]string{"entry_id"}, map[string]any{
				"entry_id": PropInt("Tandoor shopping list entry id."),
			}),
			wrap("Error reading Tandoor shopping entry", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "entry_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("entry_id is required")
				}
				entryID, err := tandoorPathID(raw, "entry_id")
				if err != nil {
					return "Error reading Tandoor shopping entry: " + err.Error(), nil
				}
				response, err := a.request(ctx, token, http.MethodGet, fmt.Sprintf("/api/shopping-list-entry/%d/", entryID), nil, nil, false)
				if err != nil {
					return nil, err
				}
				payload, err := response.JSON()
				if err != nil {
					return nil, err
				}
				entry, _ := ObjectValue(payload)
				return tandoorShoppingSummary(entry), nil
			})),
		Tool("tandoor_recipe_create", "Create a Tandoor recipe for the logged-in user (write). Provide either plain instruction steps or structured steps with ingredients, not both.",
			false, false, false, true,
			tandoorRecipeCreateSchema(),
			wrap("Error creating Tandoor recipe", func(ctx context.Context, token string, args map[string]any) (any, error) {
				steps, stepsPresent, err := StringSliceArg(args, "steps")
				if err != nil {
					return nil, err
				}
				structured, structuredPresent, err := tandoorParseSteps(args["structured_steps"])
				if err != nil {
					return nil, err
				}
				if stepsPresent && structuredPresent {
					return nil, NewValueError("provide either steps or structured_steps, not both")
				}
				name, err := StringArg(args, "name", "")
				if err != nil {
					return nil, err
				}
				cleanName, err := tandoorRequireText(name, "name", tandoorMaxName)
				if err != nil {
					return nil, err
				}
				description, err := StringArg(args, "description", "")
				if err != nil {
					return nil, err
				}
				descriptionPtr := description
				cleanDescription, err := tandoorOptionalText(&descriptionPtr, "description", tandoorMaxDescription)
				if err != nil {
					return nil, err
				}
				servings, err := IntArg(args, "servings", 1)
				if err != nil {
					return nil, err
				}
				cleanServings, err := tandoorBoundedInt(servings, "servings", 1, 1000)
				if err != nil {
					return nil, err
				}
				workingTime, err := IntArg(args, "working_time", 0)
				if err != nil {
					return nil, err
				}
				cleanWork, err := tandoorBoundedInt(workingTime, "working_time", 0, 100_000)
				if err != nil {
					return nil, err
				}
				waitingTime, err := IntArg(args, "waiting_time", 0)
				if err != nil {
					return nil, err
				}
				cleanWait, err := tandoorBoundedInt(waitingTime, "waiting_time", 0, 100_000)
				if err != nil {
					return nil, err
				}
				var stepPayload []any
				if structuredPresent {
					stepPayload, err = tandoorStructuredSteps(structured, true, nil)
				} else {
					stepPayload, err = tandoorPlainSteps(steps)
				}
				if err != nil {
					return nil, err
				}
				payload := map[string]any{
					"name": cleanName, "description": cleanDescription, "servings": cleanServings, "steps": stepPayload,
				}
				if workingTime != 0 {
					payload["working_time"] = cleanWork
				}
				if waitingTime != 0 {
					payload["waiting_time"] = cleanWait
				}
				response, err := a.request(ctx, token, http.MethodPost, "/api/recipe/", nil, payload, true)
				if err != nil {
					return nil, err
				}
				created, err := tandoorJSONBody(response)
				if err != nil {
					return nil, err
				}
				if object, ok := ObjectValue(created); ok {
					return map[string]any{"id": object["id"], "recipe": tandoorRecipeSummary(object)}, nil
				}
				return map[string]any{"id": nil, "recipe": created}, nil
			})),
		Tool("tandoor_recipe_update", "Update a Tandoor recipe for the logged-in user (write). Existing step/ingredient ids are updated in place; omit ingredient fields to keep them.",
			false, true, true, true,
			tandoorRecipeUpdateSchema(),
			wrap("Error updating Tandoor recipe", func(ctx context.Context, token string, args map[string]any) (any, error) {
				steps, stepsPresent, err := StringSliceArg(args, "steps")
				if err != nil {
					return nil, err
				}
				structured, structuredPresent, err := tandoorParseSteps(args["structured_steps"])
				if err != nil {
					return nil, err
				}
				if stepsPresent && structuredPresent {
					return nil, NewValueError("provide either steps or structured_steps, not both")
				}
				rawID, _ := ArgPresent(args, "recipe_id")
				recipeID, err := tandoorPathID(rawID, "recipe_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{}
				if raw, ok := ArgPresent(args, "name"); ok {
					text, ok := ValueString(raw)
					if !ok {
						return nil, NewValueError("name must be a string.")
					}
					clean, err := tandoorRequireText(text, "name", tandoorMaxName)
					if err != nil {
						return nil, err
					}
					payload["name"] = clean
				}
				if raw, ok := ArgPresent(args, "description"); ok {
					text, ok := ValueString(raw)
					if !ok {
						return nil, NewValueError("description must be a string.")
					}
					clean, err := tandoorOptionalText(&text, "description", tandoorMaxDescription)
					if err != nil {
						return nil, err
					}
					payload["description"] = clean
				}
				servings, err := IntArg(args, "servings", 0)
				if err != nil {
					return nil, err
				}
				if servings != 0 {
					clean, err := tandoorBoundedInt(servings, "servings", 1, 1000)
					if err != nil {
						return nil, err
					}
					payload["servings"] = clean
				}
				workingTime, err := IntArg(args, "working_time", -1)
				if err != nil {
					return nil, err
				}
				if workingTime >= 0 {
					clean, err := tandoorBoundedInt(workingTime, "working_time", 0, 100_000)
					if err != nil {
						return nil, err
					}
					payload["working_time"] = clean
				}
				waitingTime, err := IntArg(args, "waiting_time", -1)
				if err != nil {
					return nil, err
				}
				if waitingTime >= 0 {
					clean, err := tandoorBoundedInt(waitingTime, "waiting_time", 0, 100_000)
					if err != nil {
						return nil, err
					}
					payload["waiting_time"] = clean
				}
				var plainSteps []any
				if stepsPresent {
					plainSteps, err = tandoorPlainSteps(steps)
					if err != nil {
						return nil, err
					}
				}
				stepsGiven := stepsPresent || structuredPresent
				if len(payload) == 0 && !stepsGiven {
					return nil, NewValueError("at least one field to update is required")
				}
				if plainSteps != nil {
					payload["steps"] = plainSteps
				} else if structuredPresent {
					var existing map[int]map[int]bool
					hasIDs := false
					for _, step := range structured {
						if step.id != nil {
							hasIDs = true
							break
						}
					}
					if hasIDs {
						recipeResponse, err := a.request(ctx, token, http.MethodGet, fmt.Sprintf("/api/recipe/%d/", recipeID), nil, nil, false)
						if err != nil {
							return nil, err
						}
						body, err := recipeResponse.JSON()
						if err != nil {
							return nil, err
						}
						existing = tandoorExistingSteps(body)
					}
					stepPayload, err := tandoorStructuredSteps(structured, false, existing)
					if err != nil {
						return nil, err
					}
					payload["steps"] = stepPayload
				}
				response, err := a.request(ctx, token, http.MethodPatch, fmt.Sprintf("/api/recipe/%d/", recipeID), nil, payload, true)
				if err != nil {
					return nil, err
				}
				updated, err := tandoorJSONBody(response)
				if err != nil {
					return nil, err
				}
				if object, ok := ObjectValue(updated); ok {
					id := any(recipeID)
					if value, exists := object["id"]; exists {
						id = value
					}
					return map[string]any{"id": id, "recipe": tandoorRecipeSummary(object)}, nil
				}
				return map[string]any{"id": recipeID, "recipe": updated}, nil
			})),
		Tool("tandoor_recipe_delete", "Delete a Tandoor recipe owned/visible to the logged-in user (write).",
			false, true, true, true,
			SchemaObject([]string{"recipe_id"}, map[string]any{
				"recipe_id": PropInt("Tandoor recipe id."),
			}),
			wrap("Error deleting Tandoor recipe", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "recipe_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("recipe_id is required")
				}
				recipeID, err := tandoorPathID(raw, "recipe_id")
				if err != nil {
					return "Error deleting Tandoor recipe: " + err.Error(), nil
				}
				if _, err := a.request(ctx, token, http.MethodDelete, fmt.Sprintf("/api/recipe/%d/", recipeID), nil, nil, true); err != nil {
					return nil, err
				}
				return map[string]any{"id": recipeID, "deleted": true}, nil
			})),
		Tool("tandoor_recipe_import", "Import a recipe from a recipe website URL into Tandoor for the logged-in user (write).",
			false, false, false, true,
			SchemaObject([]string{"url"}, map[string]any{
				"url": PropString("Absolute http(s) recipe page URL."),
			}),
			wrap("Error importing Tandoor recipe", func(ctx context.Context, token string, args map[string]any) (any, error) {
				rawURL, err := StringArg(args, "url", "")
				if err != nil {
					return nil, err
				}
				cleanURL, err := tandoorImportURL(rawURL)
				if err != nil {
					return "Error importing Tandoor recipe: " + err.Error(), nil
				}
				scraped, err := DoRequest(ctx, a.cfg, a.client, RequestOptions{
					Method: http.MethodPost, BaseURL: a.base, Path: "/api/recipe-from-source/",
					Headers: tandoorWriteHeaders(token), JSONBody: map[string]any{"url": cleanURL}, NoRedirect: true,
				})
				if err != nil {
					return nil, err
				}
				scrapeBody, err := tandoorJSONBody(scraped)
				if err != nil {
					scrapeBody = nil
				}
				if object, ok := ObjectValue(scrapeBody); ok && Truthy(object["error"]) {
					detail := tandoorTruncateRunes(strings.TrimSpace(tandoorPyStringValue(object["msg"])), 200)
					message := "Tandoor could not import from that URL"
					if detail != "" {
						message += ": " + detail
					}
					return nil, &RuntimeError{Message: message}
				}
				if err := tandoorWriteError(scraped); err != nil {
					return nil, err
				}
				scrapeObject, _ := ObjectValue(scrapeBody)
				parsed := scrapeObject["recipe"]
				if !Truthy(parsed) {
					upstreamID := scrapeObject["recipe_id"]
					if id, ok := IntegralValue(upstreamID); ok && id > 0 {
						return map[string]any{
							"id": id, "recipe": nil, "imported_by_upstream": true, "source_url": cleanURL,
						}, nil
					}
					return nil, &RuntimeError{Message: "Tandoor could not parse a recipe from that URL"}
				}
				duplicates := []any{}
				if array, ok := ArrayValue(scrapeObject["duplicates"]); ok {
					if len(array) > tandoorMaxImportDuplicates {
						array = array[:tandoorMaxImportDuplicates]
					}
					for _, item := range array {
						if object, ok := ObjectValue(item); ok {
							duplicates = append(duplicates, map[string]any{"id": object["id"], "name": object["name"]})
						}
					}
				}
				payload, err := tandoorImportRecipePayload(parsed, cleanURL)
				if err != nil {
					return nil, err
				}
				createdResponse, err := a.request(ctx, token, http.MethodPost, "/api/recipe/", nil, payload, true)
				if err != nil {
					return nil, err
				}
				created, err := tandoorJSONBody(createdResponse)
				if err != nil {
					return nil, err
				}
				createdObject, isObject := ObjectValue(created)
				var recipeID any
				if isObject {
					recipeID = createdObject["id"]
				}
				result := map[string]any{
					"id": recipeID, "source_url": payload["source_url"], "image_imported": false,
				}
				if isObject {
					result["recipe"] = tandoorRecipeSummary(createdObject)
				} else {
					result["recipe"] = created
				}
				if len(duplicates) > 0 {
					result["duplicates"] = duplicates
				}
				parsedObject, _ := ObjectValue(parsed)
				imageURL := strings.TrimSpace(tandoorPyStringValue(parsedObject["image_url"]))
				if Truthy(recipeID) && imageURL != "" {
					id, ok := IntValue(recipeID)
					if ok {
						boundary := "ilnmors-tandoor-import"
						body := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"image_url\"\r\n\r\n%s\r\n--%s--\r\n",
							boundary, tandoorTruncateRunes(imageURL, 4096), boundary)
						imageResponse, imageErr := wave3DoBytes(ctx, a.cfg, a.client, http.MethodPut,
							a.base+fmt.Sprintf("/api/recipe/%d/image/", id),
							http.Header{
								"Authorization": {"Bearer " + token},
								"Accept":        {"application/json"},
								"Content-Type":  {"multipart/form-data; boundary=" + boundary},
							}, strings.NewReader(body))
						if imageErr != nil {
							return nil, imageErr
						}
						if imageResponse.StatusCode < 400 {
							result["image_imported"] = true
						} else {
							result["image_error"] = fmt.Sprintf("HTTP %d", imageResponse.StatusCode)
						}
					}
				}
				return result, nil
			})),
		Tool("tandoor_mealplan_create", "Add a Tandoor meal plan entry for the logged-in user (write).",
			false, false, false, true,
			SchemaObject([]string{"from_date", "meal_type_id"}, map[string]any{
				"from_date":       PropString("Start date (YYYY-MM-DD)."),
				"meal_type_id":    PropInt("Tandoor meal type id."),
				"recipe_id":       PropIntDefault("Optional Tandoor recipe id.", 0),
				"to_date":         PropStringDefault("Optional end date (YYYY-MM-DD).", ""),
				"title":           PropStringDefault("Optional entry title.", ""),
				"note":            PropStringDefault("Optional note.", ""),
				"servings":        PropIntDefault("Servings (1..1000).", 1),
				"add_to_shopping": PropBoolDefault("Also add the recipe's ingredients to the shopping list.", false),
			}),
			wrap("Error creating Tandoor meal plan", func(ctx context.Context, token string, args map[string]any) (any, error) {
				fromDate, err := StringArg(args, "from_date", "")
				if err != nil {
					return nil, err
				}
				cleanFrom, err := tandoorRequireText(fromDate, "from_date", 64)
				if err != nil {
					return nil, err
				}
				rawMealType, present, err := IntArgPresent(args, "meal_type_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("meal_type_id is required")
				}
				mealType, err := tandoorPathID(rawMealType, "meal_type_id")
				if err != nil {
					return nil, err
				}
				recipeRaw, _, err := IntArgPresent(args, "recipe_id")
				if err != nil {
					return nil, err
				}
				cleanRecipe := 0
				if recipeRaw != 0 {
					cleanRecipe, err = tandoorPathID(recipeRaw, "recipe_id")
					if err != nil {
						return nil, err
					}
				}
				servings, err := IntArg(args, "servings", 1)
				if err != nil {
					return nil, err
				}
				cleanServings, err := tandoorBoundedInt(servings, "servings", 1, 1000)
				if err != nil {
					return nil, err
				}
				extra := map[string]any{}
				toDate, err := StringArg(args, "to_date", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(toDate) != "" {
					clean, err := tandoorRequireText(toDate, "to_date", 64)
					if err != nil {
						return nil, err
					}
					extra["to_date"] = clean
				}
				title, err := StringArg(args, "title", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(title) != "" {
					clean, err := tandoorRequireText(title, "title", 64)
					if err != nil {
						return nil, err
					}
					extra["title"] = clean
				}
				note, err := StringArg(args, "note", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(note) != "" {
					clean, err := tandoorRequireText(note, "note", tandoorMaxNote)
					if err != nil {
						return nil, err
					}
					extra["note"] = clean
				}
				addToShopping, err := BoolArg(args, "add_to_shopping", false)
				if err != nil {
					return nil, err
				}
				if addToShopping {
					extra["addshopping"] = true
				}
				mealName, err := tandoorLookupName(ctx, a, token, fmt.Sprintf("/api/meal-type/%d/", mealType), "meal type")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{
					"from_date": cleanFrom, "meal_type": map[string]any{"id": mealType, "name": mealName}, "servings": cleanServings,
				}
				for key, value := range extra {
					payload[key] = value
				}
				if cleanRecipe != 0 {
					recipeName, err := tandoorLookupName(ctx, a, token, fmt.Sprintf("/api/recipe/%d/", cleanRecipe), "recipe")
					if err != nil {
						return nil, err
					}
					payload["recipe"] = map[string]any{"id": cleanRecipe, "name": recipeName}
				}
				response, err := a.request(ctx, token, http.MethodPost, "/api/meal-plan/", nil, payload, true)
				if err != nil {
					return nil, err
				}
				created, err := tandoorJSONBody(response)
				if err != nil {
					return nil, err
				}
				if object, ok := ObjectValue(created); ok {
					return map[string]any{"id": object["id"], "meal_plan": tandoorMealplanSummary(object)}, nil
				}
				return map[string]any{"id": nil, "meal_plan": created}, nil
			})),
		Tool("tandoor_mealplan_update", "Update a Tandoor meal plan entry for the logged-in user (write).",
			false, true, true, true,
			SchemaObject([]string{"mealplan_id"}, map[string]any{
				"mealplan_id":  PropInt("Tandoor meal plan id."),
				"from_date":    PropStringNull("New start date (YYYY-MM-DD)."),
				"to_date":      PropStringNull("New end date (YYYY-MM-DD)."),
				"meal_type_id": PropIntDefault("Optional meal type id to switch to.", 0),
				"recipe_id":    PropIntDefault("Optional recipe id to switch to.", 0),
				"title":        PropStringNull("New title."),
				"note":         PropStringNull("New note."),
				"servings":     PropIntDefault("New servings (1..1000); 0 keeps the current value.", 0),
			}),
			wrap("Error updating Tandoor meal plan", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "mealplan_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("mealplan_id is required")
				}
				planID, err := tandoorPathID(raw, "mealplan_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{}
				if rawDate, ok := ArgPresent(args, "from_date"); ok {
					text, ok := ValueString(rawDate)
					if !ok {
						return nil, NewValueError("from_date must be a string.")
					}
					clean, err := tandoorRequireText(text, "from_date", 64)
					if err != nil {
						return nil, err
					}
					payload["from_date"] = clean
				}
				if rawDate, ok := ArgPresent(args, "to_date"); ok {
					text, ok := ValueString(rawDate)
					if !ok {
						return nil, NewValueError("to_date must be a string.")
					}
					clean, err := tandoorRequireText(text, "to_date", 64)
					if err != nil {
						return nil, err
					}
					payload["to_date"] = clean
				}
				mealTypeRaw, _, err := IntArgPresent(args, "meal_type_id")
				if err != nil {
					return nil, err
				}
				mealType := 0
				if mealTypeRaw != 0 {
					mealType, err = tandoorPathID(mealTypeRaw, "meal_type_id")
					if err != nil {
						return nil, err
					}
				}
				recipeRaw, _, err := IntArgPresent(args, "recipe_id")
				if err != nil {
					return nil, err
				}
				cleanRecipe := 0
				if recipeRaw != 0 {
					cleanRecipe, err = tandoorPathID(recipeRaw, "recipe_id")
					if err != nil {
						return nil, err
					}
				}
				if rawTitle, ok := ArgPresent(args, "title"); ok {
					text, ok := ValueString(rawTitle)
					if !ok {
						return nil, NewValueError("title must be a string.")
					}
					clean, err := tandoorOptionalText(&text, "title", 64)
					if err != nil {
						return nil, err
					}
					payload["title"] = clean
				}
				if rawNote, ok := ArgPresent(args, "note"); ok {
					text, ok := ValueString(rawNote)
					if !ok {
						return nil, NewValueError("note must be a string.")
					}
					clean, err := tandoorOptionalText(&text, "note", tandoorMaxNote)
					if err != nil {
						return nil, err
					}
					payload["note"] = clean
				}
				servings, err := IntArg(args, "servings", 0)
				if err != nil {
					return nil, err
				}
				if servings != 0 {
					clean, err := tandoorBoundedInt(servings, "servings", 1, 1000)
					if err != nil {
						return nil, err
					}
					payload["servings"] = clean
				}
				if len(payload) == 0 && mealType == 0 && cleanRecipe == 0 {
					return nil, NewValueError("at least one field to update is required")
				}
				if mealType != 0 {
					name, err := tandoorLookupName(ctx, a, token, fmt.Sprintf("/api/meal-type/%d/", mealType), "meal type")
					if err != nil {
						return nil, err
					}
					payload["meal_type"] = map[string]any{"id": mealType, "name": name}
				}
				if cleanRecipe != 0 {
					name, err := tandoorLookupName(ctx, a, token, fmt.Sprintf("/api/recipe/%d/", cleanRecipe), "recipe")
					if err != nil {
						return nil, err
					}
					payload["recipe"] = map[string]any{"id": cleanRecipe, "name": name}
				}
				response, err := a.request(ctx, token, http.MethodPatch, fmt.Sprintf("/api/meal-plan/%d/", planID), nil, payload, true)
				if err != nil {
					return nil, err
				}
				updated, err := tandoorJSONBody(response)
				if err != nil {
					return nil, err
				}
				if object, ok := ObjectValue(updated); ok {
					id := any(planID)
					if value, exists := object["id"]; exists {
						id = value
					}
					return map[string]any{"id": id, "meal_plan": tandoorMealplanSummary(object)}, nil
				}
				return map[string]any{"id": planID, "meal_plan": updated}, nil
			})),
		Tool("tandoor_mealplan_delete", "Delete a Tandoor meal plan entry for the logged-in user (write).",
			false, true, true, true,
			SchemaObject([]string{"mealplan_id"}, map[string]any{
				"mealplan_id": PropInt("Tandoor meal plan id."),
			}),
			wrap("Error deleting Tandoor meal plan", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "mealplan_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("mealplan_id is required")
				}
				planID, err := tandoorPathID(raw, "mealplan_id")
				if err != nil {
					return "Error deleting Tandoor meal plan: " + err.Error(), nil
				}
				if _, err := a.request(ctx, token, http.MethodDelete, fmt.Sprintf("/api/meal-plan/%d/", planID), nil, nil, true); err != nil {
					return nil, err
				}
				return map[string]any{"id": planID, "deleted": true}, nil
			})),
		Tool("tandoor_shopping_entry_create", "Add an item to the logged-in user's Tandoor shopping list (write).",
			false, false, false, true,
			SchemaObject([]string{"food_name", "amount"}, map[string]any{
				"food_name": PropString("Exact food name (matched or created by Tandoor)."),
				"amount":    map[string]any{"type": "number", "description": "Positive amount."},
				"unit_name": PropStringDefault("Optional exact unit name.", ""),
			}),
			wrap("Error adding Tandoor shopping entry", func(ctx context.Context, token string, args map[string]any) (any, error) {
				foodName, err := StringArg(args, "food_name", "")
				if err != nil {
					return nil, err
				}
				cleanFood, err := tandoorRequireText(foodName, "food_name", tandoorMaxName)
				if err != nil {
					return nil, err
				}
				amount, err := FloatArg(args, "amount", 0)
				if err != nil {
					return nil, err
				}
				cleanAmount, err := tandoorPositiveAmount(amount)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"food": map[string]any{"name": cleanFood}, "amount": cleanAmount}
				unitName, err := StringArg(args, "unit_name", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(unitName) != "" {
					cleanUnit, err := tandoorRequireText(unitName, "unit_name", tandoorMaxName)
					if err != nil {
						return nil, err
					}
					payload["unit"] = map[string]any{"name": cleanUnit}
				}
				response, err := a.request(ctx, token, http.MethodPost, "/api/shopping-list-entry/", nil, payload, true)
				if err != nil {
					return nil, err
				}
				created, err := tandoorJSONBody(response)
				if err != nil {
					return nil, err
				}
				if object, ok := ObjectValue(created); ok {
					return map[string]any{"id": object["id"], "entry": tandoorShoppingSummary(object)}, nil
				}
				return map[string]any{"id": nil, "entry": created}, nil
			})),
		Tool("tandoor_shopping_entry_update", "Update a Tandoor shopping entry, including its checked state (write).",
			false, true, true, true,
			SchemaObject([]string{"entry_id"}, map[string]any{
				"entry_id": PropInt("Tandoor shopping list entry id."),
				"checked":  PropBoolNull("New checked state."),
				"amount":   map[string]any{"type": []string{"number", "null"}, "description": "New positive amount."},
			}),
			wrap("Error updating Tandoor shopping entry", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "entry_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("entry_id is required")
				}
				entryID, err := tandoorPathID(raw, "entry_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{}
				if checked, checkedPresent, err := BoolArgPresent(args, "checked"); err != nil {
					return nil, err
				} else if checkedPresent {
					payload["checked"] = checked
				}
				if rawAmount, ok := ArgPresent(args, "amount"); ok {
					amount, ok := FloatValue(rawAmount)
					if !ok {
						return nil, NewValueError("amount must be a number.")
					}
					cleanAmount, err := tandoorPositiveAmount(amount)
					if err != nil {
						return nil, err
					}
					payload["amount"] = cleanAmount
				}
				if len(payload) == 0 {
					return nil, NewValueError("checked or amount is required")
				}
				response, err := a.request(ctx, token, http.MethodPatch, fmt.Sprintf("/api/shopping-list-entry/%d/", entryID), nil, payload, true)
				if err != nil {
					return nil, err
				}
				updated, err := tandoorJSONBody(response)
				if err != nil {
					return nil, err
				}
				if object, ok := ObjectValue(updated); ok {
					id := any(entryID)
					if value, exists := object["id"]; exists {
						id = value
					}
					return map[string]any{"id": id, "entry": tandoorShoppingSummary(object)}, nil
				}
				return map[string]any{"id": entryID, "entry": updated}, nil
			})),
		Tool("tandoor_shopping_entry_delete", "Delete a Tandoor shopping list entry for the logged-in user (write).",
			false, true, true, true,
			SchemaObject([]string{"entry_id"}, map[string]any{
				"entry_id": PropInt("Tandoor shopping list entry id."),
			}),
			wrap("Error deleting Tandoor shopping entry", func(ctx context.Context, token string, args map[string]any) (any, error) {
				raw, present, err := IntArgPresent(args, "entry_id")
				if err != nil {
					return nil, err
				}
				if !present {
					return nil, NewValueError("entry_id is required")
				}
				entryID, err := tandoorPathID(raw, "entry_id")
				if err != nil {
					return "Error deleting Tandoor shopping entry: " + err.Error(), nil
				}
				if _, err := a.request(ctx, token, http.MethodDelete, fmt.Sprintf("/api/shopping-list-entry/%d/", entryID), nil, nil, true); err != nil {
					return nil, err
				}
				return map[string]any{"id": entryID, "deleted": true}, nil
			})),
		Tool("tandoor_recipe_image_transfer_info_get", "Get the authenticated raw upload/download endpoints for a Tandoor recipe image; bytes never pass through model messages (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{}), func(context.Context, map[string]any) (any, error) {
				return BuildTransferInfoJSON(TransferInfo{
					Service: "tandoor", Kind: "recipe_image", Domain: "home",
					Params: map[string]string{"recipe_id": "required Tandoor recipe id"},
					Upload: true, Download: true, MaxUploadSize: tandoorImageTransferMax, ContentTypes: tandoorImageMIMETypes,
				}), nil
			}),
	}
	return AppendTools(cat, tools...)
}

func tandoorLookupList(ctx context.Context, a *tandoorAdapter, token, target string, values url.Values, key string, page, pageSize int) (any, error) {
	response, err := a.request(ctx, token, http.MethodGet, target, values, nil, false)
	if err != nil {
		return nil, err
	}
	payload, err := response.JSON()
	if err != nil {
		return nil, err
	}
	rows := []any{}
	for _, row := range tandoorRows(payload) {
		rows = append(rows, map[string]any{"id": row["id"], "name": row["name"], "plural_name": row["plural_name"]})
	}
	result := map[string]any{"count": len(rows), key: rows}
	for name, value := range tandoorPageMetadata(payload, page, pageSize) {
		result[name] = value
	}
	return result, nil
}

func tandoorRecipeCreateSchema() json.RawMessage {
	return tandoorSchemaObject(`{
 "type":"object",
 "properties":{
  "name":{"type":"string","description":"Recipe name."},
  "description":{"type":"string","default":"","description":"Recipe description."},
  "servings":{"type":"integer","default":1,"description":"Servings (1..1000)."},
  "working_time":{"type":"integer","default":0,"description":"Working time in minutes."},
  "waiting_time":{"type":"integer","default":0,"description":"Waiting time in minutes."},
  "steps":{"type":["array","null"],"items":{"type":"string"},"default":null,"description":"Plain instruction steps; do not combine with structured_steps."},
  "structured_steps":{"type":["array","null"],"items":{"$ref":"#/$defs/TandoorStepInput"},"default":null,"description":"Structured steps with ingredients; do not combine with steps."}
 },
 "required":["name"]
` + `,` + `"$defs":` + tandoorStepDefsJSON() + `}`)
}

func tandoorRecipeUpdateSchema() json.RawMessage {
	return tandoorSchemaObject(`{
 "type":"object",
 "properties":{
  "recipe_id":{"type":"integer","description":"Tandoor recipe id."},
  "name":{"type":["string","null"],"default":null,"description":"New recipe name."},
  "description":{"type":["string","null"],"default":null,"description":"New recipe description."},
  "servings":{"type":"integer","default":0,"description":"New servings (1..1000); 0 keeps the current value."},
  "working_time":{"type":"integer","default":-1,"description":"New working time in minutes; -1 keeps the current value."},
  "waiting_time":{"type":"integer","default":-1,"description":"New waiting time in minutes; -1 keeps the current value."},
  "steps":{"type":["array","null"],"items":{"type":"string"},"default":null,"description":"Replacement plain instruction steps; do not combine with structured_steps."},
  "structured_steps":{"type":["array","null"],"items":{"$ref":"#/$defs/TandoorStepInput"},"default":null,"description":"Replacement structured steps with ingredients; do not combine with steps."}
 },
 "required":["recipe_id"]
` + `,` + `"$defs":` + tandoorStepDefsJSON() + `}`)
}

func tandoorStepDefsJSON() string {
	return `{
  "TandoorIngredientInput":{
   "type":"object","additionalProperties":false,
   "properties":{
    "id":{"type":["integer","null"],"default":null,"description":"Existing ingredient id to update (updates only; never on create)."},
    "food":{"type":["string","null"],"default":null,"description":"Food name, matched or created by Tandoor; null clears/omits food."},
    "unit":{"type":["string","null"],"default":null,"description":"Unit name, matched or created by Tandoor; null clears/omits unit."},
    "amount":{"type":["number","null"],"default":null,"description":"Amount (0 is valid); required for new non-header ingredients."},
    "note":{"type":["string","null"],"default":null,"description":"Ingredient note; empty string clears it."},
    "no_amount":{"type":["boolean","null"],"default":null,"description":"No specific amount, e.g. salt to taste."},
    "is_header":{"type":["boolean","null"],"default":null,"description":"Use as an ingredient group header."}
   }
  },
  "TandoorStepInput":{
   "type":"object","additionalProperties":false,
   "properties":{
    "id":{"type":["integer","null"],"default":null,"description":"Existing step id to update (updates only; never on create)."},
    "name":{"type":["string","null"],"default":null,"description":"Optional step name."},
    "instruction":{"type":["string","null"],"default":null,"description":"Step instruction."},
    "time":{"type":["integer","null"],"default":null,"description":"Step time in minutes."},
    "show_as_header":{"type":["boolean","null"],"default":null,"description":"Display the step as a section header."},
    "ingredients":{"type":["array","null"],"items":{"$ref":"#/$defs/TandoorIngredientInput"},"default":null,"description":"Ingredients for this step; [] clears them, omitted keeps them."}
   }
  }
 }`
}

func tandoorSchemaObject(raw string) json.RawMessage {
	decoded, err := DecodeJSON([]byte(raw))
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
	}
	object, ok := ObjectValue(decoded)
	if !ok {
		return json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
	}
	return encoded
}

// ---------------------------------------------------------------------------
// Transfers
// ---------------------------------------------------------------------------

// RegisterTandoorTransfers registers the recipe image upload and download.
func RegisterTandoorTransfers(registry *transfers.TransferRegistry, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) error {
	RegisterCredentialSpec("tandoor", "Tandoor", "token")
	if ServiceBaseURL(cfg, "tandoor") == "" || !HasAnyUserFor(cfg, credStore, "tandoor", "token") {
		return nil
	}
	adapter := &tandoorAdapter{cfg: cfg, creds: credStore, client: httpClient, base: ServiceBaseURL(cfg, "tandoor")}
	return registry.Register(transfers.TransferKind{
		Service: "tandoor", Kind: "recipe_image", Domain: "home",
		MaxBytes: tandoorImageTransferMax, ContentTypes: tandoorImageMIMETypes,
		Upload: func(ctx context.Context, in transfers.UploadRequest) (map[string]any, error) {
			ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
			token, err := adapter.token(ctx)
			if err != nil {
				return nil, err
			}
			rawID := strings.TrimSpace(in.Params["recipe_id"])
			if rawID == "" {
				return nil, NewValueError("recipe_id is required")
			}
			recipeID, err := tandoorPathID(rawID, "recipe_id")
			if err != nil {
				return nil, err
			}
			uploadName := strings.TrimSpace(in.Filename)
			if uploadName == "" {
				extension := tandoorImageExtByType[in.ContentType]
				if extension == "" {
					extension = ".jpg"
				}
				uploadName = "recipe" + extension
			}
			data, err := io.ReadAll(in.Body)
			if err != nil {
				return nil, err
			}
			boundary := "ilnmors-tandoor-transfer"
			contentType := in.ContentType
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			var body bytes.Buffer
			fmt.Fprintf(&body, "--%s\r\nContent-Disposition: form-data; name=\"image\"; filename=\"%s\"\r\nContent-Type: %s\r\n\r\n",
				boundary, uploadName, contentType)
			body.Write(data)
			fmt.Fprintf(&body, "\r\n--%s--\r\n", boundary)
			response, err := outlineDoBytes(ctx, cfg, httpClient, http.MethodPut,
				ServiceBaseURL(cfg, "tandoor")+fmt.Sprintf("/api/recipe/%d/image/", recipeID),
				http.Header{
					"Authorization": {"Bearer " + token},
					"Accept":        {"application/json"},
					"Content-Type":  {"multipart/form-data; boundary=" + boundary},
				}, bytes.NewReader(body.Bytes()), int64(body.Len()))
			if err != nil {
				return nil, err
			}
			if response.StatusCode == 401 || response.StatusCode == 403 {
				return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Tandoor rejected the image upload (HTTP %d).", response.StatusCode)}
			}
			if response.StatusCode >= 400 && response.StatusCode < 500 {
				return nil, NewValueError("Tandoor rejected the image upload (HTTP %d).", response.StatusCode)
			}
			if err := tandoorWriteError(response); err != nil {
				return nil, err
			}
			payload, err := tandoorJSONBody(response)
			if err != nil {
				return nil, err
			}
			object, ok := ObjectValue(payload)
			if !ok {
				return nil, NewValueError("unexpected Tandoor image upload response shape")
			}
			return map[string]any{
				"id": recipeID, "image": object["image"], "bytes": in.Size, "filename": uploadName,
			}, nil
		},
		Download: func(ctx context.Context, in transfers.DownloadRequest) (*transfers.DownloadResponse, error) {
			ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
			token, err := adapter.token(ctx)
			if err != nil {
				return nil, err
			}
			rawID := strings.TrimSpace(in.Params["recipe_id"])
			if rawID == "" {
				return nil, NewValueError("recipe_id is required")
			}
			recipeID, err := tandoorPathID(rawID, "recipe_id")
			if err != nil {
				return nil, err
			}
			response, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
				Method: http.MethodGet, BaseURL: ServiceBaseURL(cfg, "tandoor"),
				Path: fmt.Sprintf("/api/recipe/%d/", recipeID), Headers: tandoorReadHeaders(token),
			})
			if err != nil {
				return nil, err
			}
			if response.StatusCode != 200 {
				return &transfers.DownloadResponse{Body: io.NopCloser(bytes.NewReader(nil)), Status: response.StatusCode}, nil
			}
			payload, err := response.JSON()
			if err != nil {
				return nil, err
			}
			recipe, _ := ObjectValue(payload)
			imagePath := strings.TrimSpace(tandoorPyStringValue(recipe["image"]))
			if imagePath == "" {
				return nil, NewValueError("recipe %d has no image", recipeID)
			}
			parsedImage, err := url.Parse(imagePath)
			if err != nil {
				return nil, NewValueError("recipe image is not served by the configured Tandoor host")
			}
			baseURL, _ := url.Parse(ServiceBaseURL(cfg, "tandoor"))
			target := ""
			if parsedImage.Scheme != "" || parsedImage.Host != "" {
				if (parsedImage.Scheme != "http" && parsedImage.Scheme != "https") || baseURL == nil || parsedImage.Hostname() != baseURL.Hostname() {
					return nil, NewValueError("recipe image is not served by the configured Tandoor host")
				}
				target = parsedImage.EscapedPath()
				if parsedImage.RawQuery != "" {
					target += "?" + parsedImage.RawQuery
				}
			} else if strings.HasPrefix(imagePath, "/") {
				target = imagePath
			} else {
				target = "/" + imagePath
			}
			mediaResponse, err := wave3StreamGet(ctx, cfg, httpClient, ServiceBaseURL(cfg, "tandoor")+target, http.Header{
				"Authorization": {"Bearer " + token}, "Accept": {"image/*"},
			})
			if err != nil {
				return nil, err
			}
			if mediaResponse.StatusCode != 200 {
				status := mediaResponse.StatusCode
				_ = mediaResponse.Body.Close()
				return &transfers.DownloadResponse{Body: io.NopCloser(bytes.NewReader(nil)), Status: status}, nil
			}
			mediaType := strings.TrimSpace(strings.SplitN(mediaResponse.Header.Get("Content-Type"), ";", 2)[0])
			extension := strings.ToLower(path.Ext(parsedImage.Path))
			if !strings.HasPrefix(mediaType, "image/") {
				mediaType = tandoorContentTypeByExt[extension]
				if mediaType == "" {
					mediaType = "application/octet-stream"
				}
			}
			var contentLength *int64
			if raw := mediaResponse.Header.Get("Content-Length"); raw != "" && strings.Trim(raw, "0123456789") == "" {
				if number, err := strconv.ParseInt(raw, 10, 64); err == nil {
					contentLength = &number
				}
			}
			headers := http.Header{}
			for _, name := range []string{"Etag", "Last-Modified"} {
				if value := mediaResponse.Header.Get(name); value != "" {
					headers.Set(name, value)
				}
			}
			filename := path.Base(parsedImage.Path)
			if filename == "" || filename == "." || filename == "/" {
				filename = fmt.Sprintf("recipe-%d.jpg", recipeID)
			}
			return &transfers.DownloadResponse{
				Body: mediaResponse.Body, ContentType: mediaType, ContentLength: contentLength,
				Filename: filename, Headers: headers,
			}, nil
		},
	})
}
