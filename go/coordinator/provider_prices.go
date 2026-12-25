package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// priceSource: parse returns the rates of one page, or why it could not be read. ran: the model IDs of recent runs, for a
// page that names a model without its date.
type priceSource struct {
	name, prefix, url, document string // prefix of the provider's model IDs
	parse                       func(page string, at time.Time, ran []string) ([]contract.PriceRefreshChange, string)
}

var providerPriceSources = []priceSource{
	{"OpenAI", "gpt-", "https://developers.openai.com/api/docs/pricing", "https://developers.openai.com/api/docs/pricing.md", openAIPrices},
	{"Anthropic", "claude-", "https://platform.claude.com/docs/en/about-claude/pricing", "https://platform.claude.com/docs/en/about-claude/pricing.md", anthropicPrices},
	{"Google Gemini", "gemini-", "https://ai.google.dev/gemini-api/docs/pricing", "https://aistudio.google.com/docs/pricing.md", geminiPrices},
}

var providerPriceClient = obs.Client("provider", &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
})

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

var openAIID = regexp.MustCompile(`^(gpt-[a-z0-9.-]+)(?: \(<272K context length\))?$`)

// openAIPrices reads the Standard rates of the text models, short and long context apart, of the smaller models under them
// and of the image models, whose rows are per kind of token. A cell "-" has no rate.
func openAIPrices(page string, _ time.Time, _ []string) ([]contract.PriceRefreshChange, string) {
	section, found := priceSection(page, "### Standard pricing data")
	text, ok := pricingRows(section, []string{"Model", "Short context input", "Short context output", "Short context cached input",
		"Short context 30m write", "Short context 12h write", "Long context input", "Long context output",
		"Long context cached input", "Long context 30m write", "Long context 12h write"})
	small, okSmall := pricingRows(section, []string{"Model", "Input", "Output", "Cached input"})
	_, images, _ := strings.Cut(page, `<a id="image-generation"></a>`)
	images, _, _ = strings.Cut(images, "\nBatch\n")
	image, okImage := pricingRows(images, []string{"Model", "Modality", "Input", "Output", "Cached input"})
	if !found || !ok || !okSmall || !okImage || !strings.Contains(page, "Prices per 1M tokens.") {
		return nil, "Standard USD per-million-token tables missing, ambiguous or changed"
	}
	var rates []contract.PriceRefreshChange
	read := func(rows markdownRows, units ...string) { // a cell per unit, or the row is not understood
		for name, row := range rows {
			if m := openAIID.FindStringSubmatch(name); m != nil && len(row) == 1 && len(row[0]) == len(units) && !strings.HasSuffix(m[1], "-latest") {
				rates = append(rates, tokenRates(m[1], units, row[0])...)
			}
		}
	}
	read(text, "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "12h_cache_write_tokens",
		"long_input_tokens", "long_output_tokens", "long_cache_read_tokens", "long_cache_write_tokens", "12h_long_cache_write_tokens")
	read(small, "input_tokens", "output_tokens", "cache_read_tokens")
	for model, rows := range image {
		var lines []kindRate
		for _, row := range rows {
			if len(row) != 4 {
				lines = nil // without one kind, another one's rate would look like the lowest
				break
			}
			for i, unit := range []string{"input_tokens", "output_tokens", "cache_read_tokens"} {
				if rate, ok := tokenRate(model, unit, row[i+1]); ok && openAIID.MatchString(model) {
					lines = append(lines, kindRate{rate, []string{strings.ToLower(row[0])}})
				}
			}
		}
		rates = append(rates, kindRates(lines)...)
	}
	return rates, ""
}

// tokenRates: the rates of a table row, whose cells are one per unit.
func tokenRates(model string, units, cells []string) []contract.PriceRefreshChange {
	var rates []contract.PriceRefreshChange
	for i, unit := range units {
		if rate, ok := tokenRate(model, unit, cells[i]); ok {
			rates = append(rates, rate)
		}
	}
	return rates
}

// kindRate: one rate of a unit for some kinds of token (text, image, audio, video), all when kinds is empty.
type kindRate struct {
	contract.PriceRefreshChange
	kinds []string
}

// kindRates: usage does not record the kind of a token, so the lowest rate of a unit is the unit's price and a higher one
// gets the kind's prefix. Its presence makes a cost a lower bound (fleet_spend_items).
func kindRates(lines []kindRate) []contract.PriceRefreshChange {
	type key struct {
		unit string
		from int64
	}
	at := func(l kindRate) key { return key{l.Unit, ms(l.EffectiveFrom)} }
	low := map[key]float64{}
	for _, l := range lines {
		if p, ok := low[at(l)]; !ok || l.Price < p {
			low[at(l)] = l.Price
		}
	}
	var rates []contract.PriceRefreshChange
	based := map[key]bool{}
	for _, l := range lines {
		switch {
		case l.Price > low[at(l)]:
			for _, kind := range l.kinds {
				rate := l.PriceRefreshChange
				rate.Unit = kind + "_" + l.Unit
				rates = append(rates, rate)
			}
		case !based[at(l)]:
			based[at(l)] = true
			rates = append(rates, l.PriceRefreshChange)
		}
	}
	return rates
}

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

// anthropicTier: a name of the page without its remark; group 2 is "over" for the row of long prompts.
var anthropicTier = regexp.MustCompile(`^(Claude [A-Z][a-z]+ [0-9.]+)(?: \((?:for prompts up to 100,000 tokens|for prompts (over) 100,000 tokens|\[.*\]\(.*\))\))?$`)

// anthropicPrices reads the base rates. A cache write has the price of the 1-hour write, which
// is what the harness uses; the 5-minute one is for calls of the API (fleet_spend_items).
func anthropicPrices(page string, _ time.Time, ran []string) ([]contract.PriceRefreshChange, string) {
	section, found := priceSection(page, "## Model pricing")
	rows, ok := pricingRows(section, []string{"Model", "Base input tokens", "5m cache writes", "1h cache writes", "Cache hits and refreshes", "Output tokens"})
	if !found || !ok || !strings.Contains(page, "All prices are in USD.") {
		return nil, "Standard USD per-million-token model table missing, ambiguous or changed"
	}
	models, tiers := slices.Clone(ran), map[string][][]string{}
	for label, row := range rows {
		m := anthropicTier.FindStringSubmatch(label)
		if m == nil || len(row) != 1 {
			continue
		}
		tiers[m[1]+m[2]] = append(tiers[m[1]+m[2]], row[0])
		if id := anthropicModel(m[1]); id != "" && !slices.Contains(models, id) {
			models = append(models, id)
		}
	}
	var rates []contract.PriceRefreshChange
	for _, model := range models {
		for tier, prefix := range map[string]string{"": "", "over": "long_"} {
			row := tiers[anthropicLabel(model)+tier]
			if len(row) != 1 || len(row[0]) != 5 {
				continue
			}
			for unit, i := range map[string]int{"input_tokens": 0, "output_tokens": 4, "cache_read_tokens": 3, "cache_write_tokens": 2, "5m_cache_write_tokens": 1} {
				if m := anthropicMillion.FindStringSubmatch(row[0][i]); m != nil {
					if rate, ok := tokenRate(model, prefix+unit, m[1]); ok && (prefix == "" || i != 1) {
						rates = append(rates, rate)
					}
				}
			}
		}
	}
	return rates, ""
}

// geminiLine: one rate of a price cell: "$0.25 (text / image / video)", "$4.00, prompts > 200k tokens",
// "$0.50 (text) through December 31, 2026.", "$3.50 or $0.0053/min* (audio)".
var geminiLine = regexp.MustCompile(`^(\$[0-9]+(?:\.[0-9]+)?)(?: or \$[0-9.]+/min\*)?(?: \(([a-z /,]+)\))?(?:, prompts (<=|>) 200k(?: tokens)?)?(?: (through|starting) ([A-Z][a-z]+ [0-9]{1,2}, [0-9]{4})\.)?[*,]*$`)

// geminiAside: a line of a price cell without a token rate: cache storage by the hour (Fleet has no such usage), a note, or
// the price of an image or a second worked out from the token rate.
var geminiAside = regexp.MustCompile(`tokens per hour \(storage price\)|^Implicit caching only|^(?i:equivalent to) |^(?:and )?\$[0-9.]+ per [0-9.]+K(?:/[0-9]K)? (?:resolution )?image`)
var geminiKind = regexp.MustCompile(`text|image|audio|video`)

var geminiID = regexp.MustCompile("(?m)^\\*?\\[`(gemini-[a-z0-9.-]+)`\\]\\(/docs/models/[^)]*\\)(?:\\*|,| and)$")
var geminiCell = regexp.MustCompile(`(?s)<t[hd]>\s*(.*?)\s*</t[hd]>`)

// geminiTables: the rows of each model's Standard table by label, by the exact IDs in the lines under its heading.
func geminiTables(page string) map[string]markdownRows {
	tables := map[string]markdownRows{}
	for _, section := range strings.Split(strings.ReplaceAll(page, "\r\n", "\n"), "\n## ")[1:] {
		before, standard, found := strings.Cut(section, "\nStandard\n\n<table>")
		table, _, closed := strings.Cut(standard, "</table>")
		if !found || !closed || strings.Contains(before, "<table>") || strings.Contains(standard, "\nStandard\n") {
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
		for _, id := range geminiID.FindAllStringSubmatch(before, -1) {
			if tables[id[1]] != nil {
				rows = markdownRows{} // two sections for one model: neither is its price
			}
			tables[id[1]] = rows
		}
	}
	return tables
}

func geminiPrices(page string, now time.Time, _ []string) ([]contract.PriceRefreshChange, string) {
	tables := geminiTables(page)
	if len(tables) == 0 {
		return nil, "Standard paid USD token tables missing or changed"
	}
	var rates []contract.PriceRefreshChange
	for model, rows := range tables {
		for label, cells := range rows {
			for prefix, unit := range map[string]string{"Input price": "input_tokens", "Output price": "output_tokens", "Context caching price": "cache_read_tokens"} {
				if (label == prefix || strings.HasPrefix(label, prefix+" (")) && len(cells) == 1 {
					rates = append(rates, geminiTokenRates(model, unit, cells[0][0], now)...)
				}
			}
		}
	}
	return rates, ""
}

// geminiTokenRates: the rates of one cell, none when a line of it is not understood. A rate that ends is saved with the one
// that follows it the next day.
func geminiTokenRates(model, unit, value string, now time.Time) []contract.PriceRefreshChange {
	var lines, always []kindRate // always: the rates without a date
	ends, starts := map[time.Time]bool{}, map[time.Time]bool{}
	ended := false
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(line), `\`))
		if geminiAside.MatchString(line) {
			continue
		}
		m := geminiLine.FindStringSubmatch(line)
		if m == nil {
			return nil
		}
		u := unit
		if m[3] == ">" {
			u = "long_" + unit
		}
		rate, ok := tokenRate(model, u, m[1])
		if !ok {
			return nil
		}
		l := kindRate{rate, geminiKind.FindAllString(m[2], -1)}
		if m[4] == "" {
			always = append(always, l)
			continue
		}
		day, err := time.Parse("January 2, 2006", m[5])
		if err != nil {
			return nil
		}
		if m[4] == "through" {
			day = day.AddDate(0, 0, 1)
			ends[day] = true
			if !now.Before(day) {
				ended = true
				continue
			}
		} else {
			starts[day] = true
			l.EffectiveFrom = ptr(day.UnixMilli())
		}
		lines = append(lines, l)
	}
	if !maps.Equal(ends, starts) {
		return nil
	}
	// kindRates compares the rates of one day, so a rate without a date stands beside those of each day.
	if !ended {
		lines = append(lines, always...)
	}
	for day := range starts {
		for _, l := range always {
			l.EffectiveFrom = ptr(day.UnixMilli())
			lines = append(lines, l)
		}
	}
	return kindRates(lines)
}
