// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TurnBudgetSetting is the key of a Hive profile's settings with the turn
// budget of a persistent agent. It wins over ADJUTANT_TURN_BUDGET.
const TurnBudgetSetting = "turn_budget"

// SleepAfterSetting is the key of a Hive profile's settings with the idle time
// after which a persistent agent goes to sleep. It wins over
// ADJUTANT_SLEEP_AFTER.
const SleepAfterSetting = "sleep_after"

// ParseTurnBudget reads settings.turn_budget: a duration ("20m", "1h") or a
// number of minutes; 0 turns the budget off. set is false when it is absent or
// null.
func ParseTurnBudget(raw json.RawMessage) (d time.Duration, set bool, err error) {
	return parseMinutes(TurnBudgetSetting, raw)
}

// ParseSleepAfter reads settings.sleep_after the same way as ParseTurnBudget;
// 0 turns sleeping off.
func ParseSleepAfter(raw json.RawMessage) (d time.Duration, set bool, err error) {
	return parseMinutes(SleepAfterSetting, raw)
}

// parseMinutes reads the setting key: a duration or a number of minutes, never
// negative. set is false when it is absent or null.
func parseMinutes(key string, raw json.RawMessage) (d time.Duration, set bool, err error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, true, fmt.Errorf("settings.%s: %v", key, err)
	}
	switch t := v.(type) {
	case float64:
		d = time.Duration(t * float64(time.Minute))
	case string:
		text := strings.TrimSpace(t)
		if f, ferr := strconv.ParseFloat(text, 64); ferr == nil {
			d = time.Duration(f * float64(time.Minute))
		} else if d, err = time.ParseDuration(text); err != nil {
			return 0, true, fmt.Errorf("settings.%s must be a duration or a number of minutes, got %s", key, s)
		}
	default:
		return 0, true, fmt.Errorf("settings.%s must be a duration or a number of minutes, got %s", key, s)
	}
	if d < 0 {
		return 0, true, fmt.Errorf("settings.%s must not be negative, got %s", key, s)
	}
	return d, true, nil
}
