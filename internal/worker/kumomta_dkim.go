package worker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/khayode/email-platform/internal/delivery"
)

func requireDKIMForCampaignTransport(campaignTransport, sender string, dkimConfig *delivery.DKIMConfig, configPath string) error {
	if campaignTransport != "kumomta" {
		return nil
	}
	if dkimConfig == nil {
		return &delivery.TerminalError{
			Err: fmt.Errorf("KumoMTA requires a configured DKIM key for sender %q before injection", sender),
		}
	}

	selectors, err := loadKumoDKIMSelectors(configPath)
	if err != nil {
		return fmt.Errorf("read KumoMTA DKIM selector config before injection: %w", err)
	}
	domain := strings.ToLower(dkimConfig.Domain)
	selector, ok := selectors[domain]
	if !ok || selector == "" {
		return &delivery.TerminalError{
			Err: fmt.Errorf("KumoMTA dkim_data.toml has no selector for sender domain %q", domain),
		}
	}
	if selector != dkimConfig.Selector {
		return &delivery.TerminalError{
			Err: fmt.Errorf("KumoMTA dkim_data.toml selector for %q does not match the database DKIM selector", domain),
		}
	}
	return nil
}

func ValidateKumoDKIMConfig(path string) error {
	_, err := loadKumoDKIMSelectors(path)
	return err
}

func loadKumoDKIMSelectors(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	selectors := make(map[string]string)
	currentDomain := ""
	currentSelector := ""
	currentHeaders := []string(nil)
	selectorSeen := false
	headersSeen := false
	finishDomain := func() error {
		if currentDomain == "" {
			return nil
		}
		if !selectorSeen || currentSelector == "" {
			return fmt.Errorf("KumoMTA dkim_data.toml domain %q is missing selector", currentDomain)
		}
		if !headersSeen || len(currentHeaders) == 0 {
			return fmt.Errorf("KumoMTA dkim_data.toml domain %q is missing headers", currentDomain)
		}
		selectors[currentDomain] = currentSelector
		return nil
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[domain.") && strings.HasSuffix(line, "]") {
			if err := finishDomain(); err != nil {
				return nil, err
			}
			quotedDomain := strings.TrimSuffix(strings.TrimPrefix(line, "[domain."), "]")
			domain, err := strconv.Unquote(quotedDomain)
			if err != nil {
				return nil, fmt.Errorf("parse KumoMTA DKIM domain table: %w", err)
			}
			currentDomain = strings.ToLower(domain)
			if currentDomain == "" {
				return nil, fmt.Errorf("KumoMTA dkim_data.toml contains an empty domain table")
			}
			if _, exists := selectors[currentDomain]; exists {
				return nil, fmt.Errorf("KumoMTA dkim_data.toml has duplicate domain table %q", currentDomain)
			}
			currentSelector = ""
			currentHeaders = nil
			selectorSeen = false
			headersSeen = false
			continue
		}
		if strings.HasPrefix(line, "[") {
			if err := finishDomain(); err != nil {
				return nil, err
			}
			currentDomain = ""
			continue
		}
		if currentDomain == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = stripKumoTOMLComment(strings.TrimSpace(value))
		switch key {
		case "selector":
			if selectorSeen {
				return nil, fmt.Errorf("KumoMTA dkim_data.toml domain %q has duplicate selector", currentDomain)
			}
			selectorSeen = true
			selector, err := strconv.Unquote(value)
			if err != nil {
				return nil, fmt.Errorf("parse KumoMTA DKIM selector for %q: %w", currentDomain, err)
			}
			currentSelector = selector
		case "headers":
			if headersSeen {
				return nil, fmt.Errorf("KumoMTA dkim_data.toml domain %q has duplicate headers", currentDomain)
			}
			headersSeen = true
			if err := json.Unmarshal([]byte(value), &currentHeaders); err != nil {
				return nil, fmt.Errorf("parse KumoMTA DKIM headers for %q: %w", currentDomain, err)
			}
			for _, header := range currentHeaders {
				if strings.TrimSpace(header) == "" {
					return nil, fmt.Errorf("KumoMTA dkim_data.toml domain %q has an empty header name", currentDomain)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read KumoMTA DKIM selector config: %w", err)
	}
	if err := finishDomain(); err != nil {
		return nil, err
	}
	return selectors, nil
}

func stripKumoTOMLComment(value string) string {
	inString := false
	escaped := false
	for index, char := range value {
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' && inString {
			escaped = true
			continue
		}
		if char == '"' {
			inString = !inString
			continue
		}
		if char == '#' && !inString {
			return strings.TrimSpace(value[:index])
		}
	}
	return value
}
