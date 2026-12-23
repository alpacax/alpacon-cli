package utils

import "strings"

// ParseTagFilters converts repeated --tag arguments to the API's KEY or KEY:VALUE filters.
func ParseTagFilters(tags []string) ([]string, error) {
	var filters []string
	for _, tag := range tags {
		filter, err := tagFilter(tag)
		if err != nil {
			return nil, err
		}
		filters = append(filters, filter)
	}
	return filters, nil
}

func tagFilter(tag string) (string, error) {
	key, value, hasValue := strings.Cut(tag, "=")
	if strings.TrimSpace(key) == "" {
		return "", NewUsageExitError("--tag requires a nonempty KEY or KEY=VALUE")
	}
	if strings.Contains(tag, ",") {
		return "", NewUsageExitError("--tag cannot contain a comma because it separates filters. Repeat --tag for each condition.")
	}
	if strings.Contains(key, ":") && value == "" {
		return "", NewUsageExitError("A --tag key with a colon needs a nonempty value. Use KEY=VALUE, for example --tag cloud:region=us-east-1.")
	}
	if hasValue {
		return key + ":" + value, nil
	}
	return key, nil
}
