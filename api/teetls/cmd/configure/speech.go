package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Native OpenAI-format speech only. Never infer a tariff from a model name:
// a task plugin can use the same ID with a separate billing expression.
func speechUpdates(values []option, ratios map[string]float64) ([]option, error) {
	var updates []option
	for _, key := range []string{"CompletionRatio", "AudioCompletionRatio", "ModelRatio", "ModelPrice"} {
		var current map[string]json.RawMessage
		for _, opt := range values {
			if opt.Key != key {
				continue
			}
			if current != nil || json.Unmarshal([]byte(opt.Value), &current) != nil || current == nil {
				return nil, fmt.Errorf("invalid New API %s map", key)
			}
		}
		if current == nil {
			return nil, fmt.Errorf("missing New API %s", key)
		}
		changed := false
		for model, ratio := range ratios {
			old, ok := current[model]
			// Remove fixed-price precedence last, after all multipliers are set.
			if key == "ModelPrice" {
				if ok {
					delete(current, model)
					changed = true
				}
				continue
			}
			want := 0.0
			if key == "ModelRatio" {
				want = ratio
			}
			var actual *float64
			if ok && json.Unmarshal(old, &actual) == nil && actual != nil && *actual == want {
				continue
			}
			val, err := json.Marshal(want)
			if err != nil {
				return nil, err
			}
			current[model] = val
			changed = true
		}
		if changed {
			data, err := json.Marshal(current)
			if err != nil {
				return nil, err
			}
			updates = append(updates, option{Key: key, Value: string(data)})
		}
	}
	return updates, nil
}

func configureSpeech(values []option, raw string) error {
	if raw == "" {
		return nil
	}
	var ratios map[string]float64
	if json.Unmarshal([]byte(raw), &ratios) != nil || len(ratios) == 0 {
		return errors.New("NEWAPI_TTS_RATIOS requires a model-to-ratio object")
	}
	for model, ratio := range ratios {
		if model == "" || strings.TrimSpace(model) != model || strings.Contains(model, "*") || ratio <= 0 {
			return errors.New("expected explicit TTS model and positive character ratio")
		}
	}
	updates, err := speechUpdates(values, ratios)
	if err != nil {
		return err
	}
	for _, update := range updates {
		if _, err = requestOptions(http.MethodPut, update); err != nil {
			return fmt.Errorf("set %s: %w", update.Key, err)
		}
	}
	fresh, err := options(http.MethodGet)
	if err != nil {
		return err
	}
	remaining, err := speechUpdates(fresh, ratios)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("speech pricing readback mismatch for %s", remaining[0].Key)
	}
	for _, item := range fresh {
		if item.Key == "RetryTimes" && item.Value == "0" {
			return nil
		}
	}
	return errors.New("retry budget changed during speech setup")
}
