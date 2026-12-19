package gitlab

import (
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const patchFeedURL = "https://docs.gitlab.com/releases/patch-releases.xml"

type Advisory struct {
	Status string
	IDs    []string
	Reason string
}

type patchEntry struct {
	Title   string `xml:"title"`
	Content string `xml:"content"`
}

var (
	patchTitle       = regexp.MustCompile(`^GitLab (?:Critical )?(?:Patch|Security) Release: ([0-9]+\.[0-9]+\.[0-9]+(?:, [0-9]+\.[0-9]+\.[0-9]+)*)$`)
	advisoryRows     = regexp.MustCompile(`(?is)<tr(?:\s[^>]*)?>.*?</tr>`)
	advisoryCells    = regexp.MustCompile(`(?is)<td(?:\s[^>]*)?>(.*?)</td>`)
	advisoryHeadings = regexp.MustCompile(`(?is)<h[23](?:\s[^>]*)?>(.*?)</h[23]>`)
	advisoryTags     = regexp.MustCompile(`(?s)<[^>]+>`)
	advisoryCVE      = regexp.MustCompile(`\bCVE-[0-9]{4}-[0-9]{4,}\b`)
	advisoryImpact   = regexp.MustCompile(`(?is)<strong>\s*(?:Impacted|Affected) Versions:?\s*</strong>(.*?)(?:<br\b[^>]*>|</p>)`)
	advisoryProduct  = regexp.MustCompile(`(?i)^:?\s*GitLab(?:[ -])(CE/EE|CE|EE):\s*(.+)$`)
	legacyImpact     = regexp.MustCompile(`(?i)\bGitLab[ -](CE/EE|CE|EE) affecting (?:all )?versions ((?:from )?(?:[0-9]+\.[0-9]+(?:\.[0-9]+)? )?(?:before|prior to) [0-9]+\.[0-9]+\.[0-9]+(?:(?:, and |, | and )[0-9]+\.[0-9]+(?:\.[0-9]+)? (?:before|prior to) [0-9]+\.[0-9]+\.[0-9]+)*)`)
	advisoryRange    = regexp.MustCompile(`^(?:from )?(?:([0-9]+\.[0-9]+(?:\.[0-9]+)?) )?before ([0-9]+\.[0-9]+\.[0-9]+)$`)
	advisoryBranch   = regexp.MustCompile(`^all ([0-9]+\.[0-9]+) versions$`)
	advisoryScore    = regexp.MustCompile(`\bCVSS:? ([0-9]+(?:\.[0-9]+)?)\b`)
)

func AssessAdvisory(ctx context.Context, current, next Version) Advisory {
	unknown := Advisory{Status: "unknown", Reason: "could not download GitLab patch announcements"}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, patchFeedURL, nil)
	if err != nil {
		return unknown
	}
	response, err := httpClient().Do(request)
	if err != nil {
		return unknown
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		unknown.Reason = fmt.Sprintf("GitLab patch feed returned HTTP %d", response.StatusCode)
		return unknown
	}
	const maxFeed = 8 << 20
	var feed struct {
		XMLName xml.Name     `xml:"http://www.w3.org/2005/Atom feed"`
		Title   string       `xml:"title"`
		Entries []patchEntry `xml:"entry"`
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxFeed+1))
	if err != nil {
		return unknown
	}
	if len(data) > maxFeed {
		unknown.Reason = "GitLab patch feed exceeds 8 MiB"
		return unknown
	}
	if xml.Unmarshal(data, &feed) != nil || feed.Title != "GitLab Patch Releases" {
		unknown.Reason = "unexpected GitLab patch feed format"
		return unknown
	}
	return classifyAdvisory(feed.Entries, current, next)
}

func releaseNumber(text string) ([3]int64, bool) {
	var number [3]int64
	parts := strings.Split(text, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return number, false
	}
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil || value < 0 {
			return number, false
		}
		number[i] = value
	}
	return number, true
}

func advisoryText(markup string) string {
	return strings.Join(strings.Fields(html.UnescapeString(advisoryTags.ReplaceAllString(markup, " "))), " ")
}

func affectedVersion(section string, current Version) (bool, bool) {
	match := advisoryImpact.FindStringSubmatch(section)
	var product []string
	if match != nil {
		impact := advisoryText(match[1])
		product = advisoryProduct.FindStringSubmatch(impact)
		if strings.HasPrefix(impact, "GitLab AI Gateway:") {
			return false, true
		}
	} else {
		product = legacyImpact.FindStringSubmatch(advisoryText(section))
	}
	if product == nil {
		return false, false
	}
	if !strings.EqualFold(product[1], "CE/EE") && !strings.EqualFold(product[1], current.Edition) {
		return false, true
	}
	installed := current.Numbers[:3]
	ranges := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(product[2]), "all versions "), "versions ")
	ranges = strings.NewReplacer("prior to", "before", ", and ", ", ", " and ", ", ").Replace(ranges)
	affected, known := false, true
	for candidate := range strings.SplitSeq(strings.TrimSuffix(ranges, "."), ", ") {
		if branch := advisoryBranch.FindStringSubmatch(candidate); branch != nil {
			version, valid := releaseNumber(branch[1])
			known = known && valid
			affected = affected || valid && slices.Equal(installed[:2], version[:2])
			continue
		}
		match := advisoryRange.FindStringSubmatch(candidate)
		if match == nil {
			known = false
			continue
		}
		upper, valid := releaseNumber(match[2])
		var lower [3]int64
		if match[1] != "" {
			var lowerValid bool
			lower, lowerValid = releaseNumber(match[1])
			valid = valid && lowerValid
		}
		known = known && valid && slices.Compare(lower[:], upper[:]) < 0
		if valid && slices.Compare(lower[:], installed) <= 0 && slices.Compare(installed, upper[:]) < 0 {
			affected = true
		}
	}
	return affected, known || affected
}

func releaseAdvisories(content string, current Version) ([]string, bool) {
	critical := make(map[string]bool)
	assessed := make(map[string]bool)
	severity := make(map[string]string)
	for _, row := range advisoryRows.FindAllString(content, -1) {
		cells := advisoryCells.FindAllStringSubmatch(row, 3)
		if len(cells) != 2 {
			continue
		}
		label := strings.ToLower(advisoryText(cells[1][1]))
		switch label {
		case "critical", "high", "medium", "low", "informational":
			severity[advisoryText(cells[0][1])] = label
		}
	}
	unknown := false
	headings := advisoryHeadings.FindAllStringSubmatchIndex(content, -1)
	for i, heading := range headings {
		title := advisoryText(content[heading[2]:heading[3]])
		end := len(content)
		if i+1 < len(headings) {
			end = headings[i+1][0]
		}
		section := content[heading[1]:end]
		id := advisoryCVE.FindString(title)
		label, inTable := severity[title]
		delete(severity, title)
		if !inTable && id != "" && strings.HasPrefix(title, id+" - ") {
			shortTitle := strings.TrimPrefix(title, id+" - ")
			label, inTable = severity[shortTitle]
			delete(severity, shortTitle)
		}
		if id == "" && !inTable {
			continue
		}
		affected, known := affectedVersion(section, current)
		if !known {
			if !inTable && assessed[id] && title == "Detecting "+id+" Exploitation Attempts" && !advisoryImpact.MatchString(section) {
				continue
			}
			unknown = true
			continue
		}
		if id != "" {
			assessed[id] = true
		}
		if !affected {
			continue
		}
		if score := advisoryScore.FindStringSubmatch(advisoryText(section)); score != nil && label == "" {
			value, err := strconv.ParseFloat(score[1], 64)
			if err == nil && value >= 0 && value <= 10 {
				label = "normal"
				if value >= 9 {
					label = "critical"
				}
			}
		}
		if label == "" {
			unknown = true
			continue
		}
		if label == "critical" {
			if id == "" {
				id = advisoryCVE.FindString(advisoryText(section))
			}
			if id != "" {
				critical[id] = true
			} else {
				unknown = true
			}
		}
	}
	for _, label := range severity {
		unknown = unknown || label == "critical"
	}
	if len(headings) == 0 || !strings.Contains(content, "Security fixes") && strings.Contains(content, "CVE-") {
		unknown = true
	}
	ids := make([]string, 0, len(critical))
	for id := range critical {
		ids = append(ids, id)
	}
	return ids, !unknown
}

func classifyAdvisory(entries []patchEntry, current, next Version) Advisory {
	result := Advisory{Status: "unknown"}
	if next.Base == "" {
		next = current
	}
	required := next
	if next.Numbers[2] == 0 && pair(next) != pair(current) {
		required = current
	}
	hasReleases, found, uncertain := false, false, false
	installed, target := current.Numbers[:3], next.Numbers[:3]
	for _, entry := range entries {
		match := patchTitle.FindStringSubmatch(entry.Title)
		if match == nil {
			continue
		}
		newer, onPath := false, false
		for number := range strings.SplitSeq(match[1], ", ") {
			version, valid := releaseNumber(number)
			if !valid {
				continue
			}
			hasReleases = true
			sinceInstalled := slices.Compare(version[:], installed)
			beforeTarget := slices.Compare(version[:], target)
			newer = newer || sinceInstalled > 0
			matches := slices.Equal(version[:], required.Numbers[:3])
			found = found || matches
			between := sinceInstalled > 0 && beforeTarget < 0
			sameBranch := slices.Equal(version[:2], installed[:2]) || slices.Equal(version[:2], target[:2])
			onPath = onPath || matches || beforeTarget == 0 || between && sameBranch
		}
		if !newer && !onPath {
			continue
		}
		ids, known := releaseAdvisories(entry.Content, current)
		result.IDs = append(result.IDs, ids...)
		uncertain = uncertain || !known && (onPath || newer && strings.HasPrefix(entry.Title, "GitLab Critical "))
	}
	if len(result.IDs) > 0 {
		result.Status = "critical"
		slices.Sort(result.IDs)
		result.IDs = slices.Compact(result.IDs)
	} else if !hasReleases {
		result.Reason = "no recognized releases in GitLab patch feed"
	} else if uncertain {
		result.Reason = "could not interpret all relevant GitLab patch announcements"
	} else if !found {
		result.Reason = "no GitLab patch announcement for " + required.Base
		if required.Numbers[2] == 0 {
			result.Status = "not listed"
		}
	} else {
		result.Status = "normal"
	}
	return result
}
