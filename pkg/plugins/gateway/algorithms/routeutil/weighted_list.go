/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package routeutil

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MaxWeightCoefficient is the largest weight coefficient a weighted list may carry.
const MaxWeightCoefficient = 1000000

// WeightedItem is one entry of a weighted list such as "prefix-cache:2,least-request".
type WeightedItem struct {
	Name        string
	Coefficient int // Integer weight coefficient (0 to 1000000)
}

// ParseWeightedList parses a comma-separated list of "name" or "name:weight" entries. It is the
// syntax of multi-strategy routing strings and of PD scorer lists.
// - Weight coefficients must be integers in range [0, 1000000].
// - Default weight coefficient is 1 if omitted.
// - Weight coefficient 0 means the entry should be skipped.
func ParseWeightedList(list string) ([]WeightedItem, error) {
	if list == "" {
		return nil, errors.New("empty routing algorithm")
	}

	parts := strings.Split(list, ",")
	if len(parts) == 0 {
		return nil, errors.New("invalid routing algorithm format")
	}

	var items []WeightedItem

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, errors.New("empty algorithm name")
		}

		name := part
		coefInt := 1 // Default weight coefficient is 1

		if strings.Contains(part, ":") {
			subParts := strings.Split(part, ":")
			if len(subParts) != 2 {
				return nil, fmt.Errorf("invalid algorithm format: %s", part)
			}
			name = strings.TrimSpace(subParts[0])
			if name == "" {
				return nil, fmt.Errorf("empty algorithm name in: %s", part)
			}

			coefStr := strings.TrimSpace(subParts[1])
			parsedCoef, err := strconv.Atoi(coefStr)
			if err != nil {
				return nil, fmt.Errorf("invalid weight coefficient in: %s (must be an integer)", part)
			}
			if parsedCoef < 0 || parsedCoef > MaxWeightCoefficient {
				return nil, fmt.Errorf("weight coefficient out of bounds [0, 1000000] in: %s", part)
			}
			coefInt = parsedCoef
		}

		// If weight coefficient is 0, we skip this algorithm entirely
		if coefInt > 0 {
			items = append(items, WeightedItem{Name: name, Coefficient: coefInt})
		}
	}

	if len(items) == 0 {
		return nil, errors.New("no valid algorithms found (all weight coefficients were 0)")
	}

	return items, nil
}
