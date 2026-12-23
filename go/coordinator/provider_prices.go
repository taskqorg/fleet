package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// priceSource: parse returns the rates and the gaps of one reading. outside: what the published page prices and
// Fleet's usage cannot; the reply names it beside the gaps, and it opens no Problem.
type priceSource struct {
	name, prefix, url, document, outside string // prefix of the provider's model IDs
	parse                                func(page string, at time.Time, models []db.PriceModelsRow) ([]contract.PriceRefreshChange, []string)
}

var providerPriceSources = []priceSource{
	{"OpenAI", "gpt-", "https://developers.openai.com/api/docs/pricing", "https://developers.openai.com/api/docs/pricing.md",
		"Long-context rates and 30m/12h cache-write rates require per-request context and retention data", openAIPrices},
	{"Anthropic", "claude-", "https://platform.claude.com/docs/en/about-claude/pricing", "https://platform.claude.com/docs/en/about-claude/pricing.md",
		"5m/1h cache-write rates require retention data", anthropicPrices},
	{"Google Gemini", "gemini-", "https://ai.google.dev/gemini-api/docs/pricing", "https://aistudio.google.com/docs/pricing.md",
		"Cache storage priced per token-hour has no Fleet usage unit", geminiPrices},
}

var providerPriceClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func fetchProviderPrice(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := providerPriceClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// Refuse oversized documents without interpreting a truncated table as a complete source.
	const maxDocument = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxDocument {
		return "", fmt.Errorf("pricing document exceeds %d bytes", maxDocument)
	}
	return string(body), nil
}

type markdownRows map[string][][]string

// Match the whole heading line and stop at the next heading at the same or higher level.
func priceSection(page, heading string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(page, "\r\n", "\n"), "\n")
	level := strings.IndexByte(heading, ' ')
	start := -1
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == heading {
			if start >= 0 {
				return "", false
			}
			start = i
		}
	}
	if start < 0 {
		return "", false
	}
	end := len(lines)
	for i := start + 1; i < end; i++ {
		line := strings.TrimSpace(lines[i])
		if n := strings.IndexByte(line, ' '); n > 0 && n <= level && line[:n] == strings.Repeat("#", n) {
			end = i
			break
		}
	}
	return strings.Join(lines[start+1:end], "\n"), true
}

var markdownSeparator = regexp.MustCompile(`^:?-{3,}:?$`)

func pricingRows(section string, headers []string) (markdownRows, bool) {
	rows := markdownRows{}
	table := false
	matched := 0
	lines := strings.Split(section, "\n")
	for i, line := range lines {
		cells := priceCells(line)
		if len(cells) == 0 {
			table = false
			continue
		}
		if strings.Join(cells, "|") == strings.Join(headers, "|") {
			if i+1 == len(lines) || !priceSeparator(priceCells(lines[i+1]), len(headers)) {
				return nil, false
			}
			matched++
			table = true
			continue
		}
		if table && !priceSeparator(cells, len(headers)) {
			rows[cells[0]] = append(rows[cells[0]], cells[1:])
		}
	}
	return rows, matched == 1
}

func priceCells(line string) []string {
	line = strings.TrimSpace(line)
	if len(line) < 2 || line[0] != '|' || line[len(line)-1] != '|' {
		return nil
	}
	cells := strings.Split(line[1:len(line)-1], "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

func priceSeparator(cells []string, width int) bool {
	if len(cells) != width {
		return false
	}
	for _, cell := range cells {
		if !markdownSeparator.MatchString(cell) {
			return false
		}
	}
	return true
}

var usdMillion = regexp.MustCompile(`^\$([0-9]+(?:\.[0-9]+)?)$`)
var anthropicMillion = regexp.MustCompile(`^(\$[0-9]+(?:\.[0-9]+)?) / MTok(?:<sup>[0-9]+</sup>)?$`)

func tokenRate(subject, unit, amount string) (contract.PriceRefreshChange, bool) {
	match := usdMillion.FindStringSubmatch(amount)
	if match == nil {
		return contract.PriceRefreshChange{}, false
	}
	price, err := strconv.ParseFloat(match[1]+"e-6", 64)
	if err != nil || (price == 0 && strings.Trim(match[1], "0.") != "") {
		return contract.PriceRefreshChange{}, false
	}
	return contract.PriceRefreshChange{Subject: subject, Unit: unit, Price: price, Currency: "USD"}, true
}

func openAIPrices(page string, _ time.Time, models []db.PriceModelsRow) ([]contract.PriceRefreshChange, []string) {
	section, found := priceSection(page, "### Standard pricing data")
	rows, ok := pricingRows(section, []string{"Model", "Short context input", "Short context output", "Short context cached input",
		"Short context 30m write", "Short context 12h write", "Long context input", "Long context output",
		"Long context cached input", "Long context 30m write", "Long context 12h write"})
	if !found || !ok || !strings.Contains(page, "Prices per 1M tokens.") {
		return nil, []string{"Standard USD per-million-token context table missing, ambiguous or changed"}
	}
	gaps := []string{}
	var rates []contract.PriceRefreshChange
	for _, m := range pageModels(models, rows, func(name string) string { return openAIID.FindString(name) }) {
		modelRates, modelGaps := readTokenRow(rows[m.Model], m.Model, 10, []int{0, 1, 2}, usdMillion)
		if rates = append(rates, modelRates...); m.Ran && !m.Priced {
			gaps = append(gaps, modelGaps...)
		}
	}
	return rates, gaps
}

// pageModels adds the models that the page itself names, so a new one has its price before its first run.
func pageModels(models []db.PriceModelsRow, rows markdownRows, id func(string) string) []db.PriceModelsRow {
	out := slices.Clone(models)
	for name := range rows {
		m := id(name)
		if m != "" && !strings.HasSuffix(m, "-latest") && !slices.ContainsFunc(out, func(r db.PriceModelsRow) bool { return r.Model == m }) {
			out = append(out, db.PriceModelsRow{Model: m})
		}
	}
	slices.SortFunc(out, func(a, b db.PriceModelsRow) int { return strings.Compare(a.Model, b.Model) })
	return out
}

var openAIID = regexp.MustCompile(`^gpt-[a-z0-9.-]+$`)

var anthropicName = regexp.MustCompile(`^Claude ([A-Z][a-z]+) ([0-9]+)(?:\.([0-9]+))?$`)

// anthropicModel: the ID of a name on the page from version 5 on. Older IDs carry a date that the page does not show.
func anthropicModel(name string) string {
	m := anthropicName.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	if major, err := strconv.Atoi(m[2]); err != nil || major < 5 {
		return ""
	}
	id := "claude-" + strings.ToLower(m[1]) + "-" + m[2]
	if m[3] != "" {
		id += "-" + m[3]
	}
	return id
}

var anthropicID = regexp.MustCompile(`^claude-([a-z]+)-([0-9]{1,2})(?:-([0-9]{1,2}))?(?:-20[0-9]{6})?$`)

// anthropicLabel: the page's name of a model ID, "Claude Haiku 4.5" for claude-haiku-4-5-20251001; "" for another form.
func anthropicLabel(id string) string {
	m := anthropicID.FindStringSubmatch(id)
	if m == nil {
		return ""
	}
	label := "Claude " + strings.ToUpper(m[1][:1]) + m[1][1:] + " " + m[2]
	if m[3] != "" {
		label += "." + m[3]
	}
	return label
}

func anthropicPrices(page string, _ time.Time, models []db.PriceModelsRow) ([]contract.PriceRefreshChange, []string) {
	section, found := priceSection(page, "## Model pricing")
	rows, ok := pricingRows(section, []string{"Model", "Base input tokens", "5m cache writes", "1h cache writes", "Cache hits and refreshes", "Output tokens"})
	if !found || !ok || !strings.Contains(page, "All prices are in USD.") {
		return nil, []string{"Standard USD per-million-token model table missing, ambiguous or changed"}
	}
	gaps := []string{}
	var rates []contract.PriceRefreshChange
	for _, m := range pageModels(models, rows, anthropicModel) {
		modelRates, modelGaps := readTokenRow(rows[anthropicLabel(m.Model)], m.Model, 5, []int{0, 4, 3}, anthropicMillion)
		if rates = append(rates, modelRates...); m.Ran && !m.Priced {
			gaps = append(gaps, modelGaps...)
		}
	}
	return rates, gaps
}

func readTokenRow(rows [][]string, model string, width int, columns []int, pattern *regexp.Regexp) ([]contract.PriceRefreshChange, []string) {
	if len(rows) != 1 || len(rows[0]) != width {
		return nil, []string{model + ": exact Standard row missing, ambiguous or changed"}
	}
	var rates []contract.PriceRefreshChange
	var gaps []string
	for i, column := range columns {
		cell := rows[0][column]
		if pattern == anthropicMillion {
			match := pattern.FindStringSubmatch(cell)
			if match != nil {
				cell = match[1]
			}
		}
		if rate, ok := tokenRate(model, priceUnits[i], cell); ok && pattern.MatchString(rows[0][column]) {
			rates = append(rates, rate)
		} else {
			gaps = append(gaps, model+" "+priceUnits[i]+": no uniform USD per-million-token rate")
		}
	}
	return rates, gaps
}

var geminiTransition = regexp.MustCompile(`^(\$[0-9]+(?:\.[0-9]+)?) through ([A-Z][a-z]+ [0-9]{1,2}, [0-9]{4})\.\n(\$[0-9]+(?:\.[0-9]+)?) starting ([A-Z][a-z]+ [0-9]{1,2}, [0-9]{4})\.$`)
var geminiStorage = regexp.MustCompile(`^\$[0-9]+(?:\.[0-9]+)? / 1,000,000 tokens per hour \(storage price\)(?: (?:through|starting) [A-Z][a-z]+ [0-9]{1,2}, [0-9]{4}\.)?$`)

var geminiID = regexp.MustCompile("^\\*\\[`(gemini-[a-z0-9.-]+)`\\]\\(/docs/models/(gemini-[a-z0-9.-]+)\\)\\*$")
var geminiCell = regexp.MustCompile(`(?s)<t[hd]>\s*(.*?)\s*</t[hd]>`)

// geminiTables: the rows of each model's Standard table by label, by the exact ID in the line under its heading.
func geminiTables(page string) map[string]markdownRows {
	tables := map[string]markdownRows{}
	for _, section := range strings.Split(strings.ReplaceAll(page, "\r\n", "\n"), "\n## ")[1:] {
		id := ""
		for _, line := range strings.Split(section, "\n") {
			if m := geminiID.FindStringSubmatch(line); m != nil && m[1] == m[2] {
				id = m[1]
				break
			}
		}
		before, standard, found := strings.Cut(section, "\nStandard\n\n<table>")
		table, _, closed := strings.Cut(standard, "</table>")
		if id == "" || !found || !closed || strings.Contains(before, "<table>") || strings.Contains(standard, "\nStandard\n") {
			continue
		}
		if tables[id] != nil {
			tables[id] = markdownRows{} // two sections for one model: neither is its price
			continue
		}
		rows := markdownRows{}
		for i, raw := range strings.Split(table, "<tr>")[1:] {
			cells := []string{}
			for _, m := range geminiCell.FindAllStringSubmatch(raw, -1) {
				cells = append(cells, m[1])
			}
			if i == 0 {
				if strings.Join(cells, "|") != "Feature|Free Tier|Paid Tier, per 1M tokens in USD" {
					break
				}
			} else if len(cells) == 3 {
				rows[cells[0]] = append(rows[cells[0]], cells[2:])
			}
		}
		if len(rows) > 0 {
			tables[id] = rows
		}
	}
	return tables
}

func geminiPrices(page string, now time.Time, models []db.PriceModelsRow) ([]contract.PriceRefreshChange, []string) {
	tables := geminiTables(page)
	if len(tables) == 0 {
		return nil, []string{"Standard paid USD token tables missing or changed"}
	}
	named := markdownRows{}
	for id := range tables {
		named[id] = nil
	}
	gaps := []string{}
	var rates []contract.PriceRefreshChange
	for _, m := range pageModels(models, named, func(id string) string { return id }) {
		for i, label := range []string{"Input price", "Output price (including thinking tokens)", "Context caching price"} {
			var parsed []contract.PriceRefreshChange
			if cell := tables[m.Model][label]; len(cell) == 1 {
				lines := []string{}
				for _, line := range strings.Split(cell[0][0], "\n") {
					line = strings.TrimSpace(line)
					if priceUnits[i] != "cache_read_tokens" || !geminiStorage.MatchString(line) && line != "Implicit caching only (explicit caching is not supported)." {
						lines = append(lines, strings.TrimSuffix(line, " (text / image / video / audio)")) // one rate for every kind of input
					}
				}
				parsed = geminiTokenRates(m.Model, priceUnits[i], strings.Join(lines, "\n"), now)
			}
			if parsed == nil && m.Ran && !m.Priced {
				gaps = append(gaps, m.Model+" "+priceUnits[i]+": no uniform Standard USD token rate or confirmed date transition")
			}
			rates = append(rates, parsed...)
		}
	}
	return rates, gaps
}

func geminiTokenRates(model, unit, value string, now time.Time) []contract.PriceRefreshChange {
	if rate, ok := tokenRate(model, unit, value); ok {
		return []contract.PriceRefreshChange{rate}
	}
	match := geminiTransition.FindStringSubmatch(value)
	if match == nil {
		return nil
	}
	last, errLast := time.Parse("January 2, 2006", match[2])
	next, errNext := time.Parse("January 2, 2006", match[4])
	old, oldOK := tokenRate(model, unit, match[1])
	newRate, newOK := tokenRate(model, unit, match[3])
	if errLast != nil || errNext != nil || !last.AddDate(0, 0, 1).Equal(next) || !oldOK || !newOK {
		return nil
	}
	effective := next.UnixMilli()
	newRate.EffectiveFrom = &effective
	if now.Before(next) {
		return []contract.PriceRefreshChange{old, newRate}
	}
	return []contract.PriceRefreshChange{newRate}
}
