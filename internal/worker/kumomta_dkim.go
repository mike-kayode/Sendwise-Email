package worker

import (
	"bufio"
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

func loadKumoDKIMSelectors(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	selectors := make(map[string]string)
	currentDomain := ""
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "[domain.") && strings.HasSuffix(line, "]") {
			quotedDomain := strings.TrimSuffix(strings.TrimPrefix(line, "[domain."), "]")
			domain, err := strconv.Unquote(quotedDomain)
			if err != nil {
				return nil, fmt.Errorf("parse KumoMTA DKIM domain table: %w", err)
			}
			currentDomain = strings.ToLower(domain)
			selectors[currentDomain] = ""
			continue
		}
		if strings.HasPrefix(line, "[") {
			currentDomain = ""
			continue
		}
		if currentDomain == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "selector" {
			continue
		}
		selector, err := strconv.Unquote(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("parse KumoMTA DKIM selector: %w", err)
		}
		selectors[currentDomain] = selector
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read KumoMTA DKIM selector config: %w", err)
	}
	return selectors, nil
}
