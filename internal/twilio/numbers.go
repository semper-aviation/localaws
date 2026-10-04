package twilio

import (
	"regexp"
	"strings"
)

// plan is how one country writes its numbers: the calling code, the trunk
// prefix a national number starts with (dropped in E.164), how many digits
// the national significant number has, and its national format. Each format
// is "<leading digits>:<pattern>", where # stands for a digit and the pattern
// fits a number of exactly that many digits.
type plan struct {
	region, calling, trunk string
	min, max               int
	formats                []string
}

// plans covers the common countries, with lengths and formats as
// libphonenumber (which Lookup is built on) has them. Numbers elsewhere are
// INVALID_COUNTRY_CODE to Lookup; the North American members besides the US
// and Canada share the US plan and are told apart by area code.
var plans = []plan{
	{"US", "1", "1", 10, 10, nil},
	{"GB", "44", "0", 9, 10, []string{"2:0## #### ####", "7:0#### ######", "1:0#### ######", "1:0#### #####", ":0### ### ####"}},
	{"IE", "353", "0", 7, 9, []string{"1:0# ### ####", ":0## ### ####", ":0## ### ###", ":0## #####"}},
	{"FR", "33", "0", 9, 9, []string{":0# ## ## ## ##"}},
	{"DE", "49", "0", 6, 13, []string{"15:0#### #######", "16:0### #######", "17:0### #######", "17:0### ########", "30:0## ########", "40:0## ########", "89:0## ########"}},
	{"ES", "34", "", 9, 9, []string{":### ## ## ##"}},
	{"IT", "39", "", 6, 11, []string{"3:### ### ####", "02:## #### ####", "06:## #### ####"}},
	{"NL", "31", "0", 9, 9, []string{"6:0# ########", ":0## ### ####"}},
	{"CH", "41", "0", 9, 9, []string{":0## ### ## ##"}},
	{"AU", "61", "0", 9, 9, []string{"4:0### ### ###", ":0# #### ####"}},
	{"NZ", "64", "0", 8, 10, []string{"2:0## ### ####", "2:0## #### ####", ":0# ### ####"}},
	{"MX", "52", "", 10, 10, []string{"55:## #### ####", "33:## #### ####", "81:## #### ####", ":### ### ####"}},
	{"BR", "55", "0", 10, 11, []string{":(##) #####-####", ":(##) ####-####"}},
	{"JP", "81", "0", 9, 10, []string{"3:0#-####-####", "6:0#-####-####", ":0##-####-####", ":0##-###-####"}},
	{"IN", "91", "0", 10, 10, []string{"6:0##### #####", "7:0##### #####", "8:0##### #####", "9:0##### #####", ":0## #### ####"}},
	{"ZA", "27", "0", 9, 9, []string{":0## ### ####"}},
	{"AE", "971", "0", 8, 9, []string{"5:0## ### ####", ":0# ### ####"}},
}

// nanpRegions are the area codes of the North American Numbering Plan
// members other than the US.
var nanpRegions = map[string]string{}

func init() {
	for region, codes := range map[string]string{
		"CA": "204 226 236 249 250 257 263 289 306 343 354 365 367 368 382 403 416 418 428 431 437 438 450 460 468 474 506 514 519 548 579 581 584 587 600 604 613 639 647 672 683 705 709 742 753 778 780 782 807 819 825 867 873 879 902 905 942",
		"PR": "787 939", "VI": "340", "GU": "671", "AS": "684", "MP": "670", "BS": "242", "BB": "246", "AI": "264",
		"AG": "268", "VG": "284", "KY": "345", "BM": "441", "GD": "473", "TC": "649", "MS": "664", "SX": "721",
		"LC": "758", "DM": "767", "VC": "784", "DO": "809 829 849", "TT": "868", "KN": "869", "JM": "876 658",
	} {
		for _, code := range strings.Fields(codes) {
			nanpRegions[code] = region
		}
	}
}

// planFor finds a country's plan; every NANP member uses the US one.
func planFor(region string) (plan, bool) {
	for _, p := range plans {
		if p.region == region {
			return p, true
		}
	}
	for _, r := range nanpRegions {
		if r == region {
			return plans[0], true
		}
	}
	return plan{}, false
}

// planForCalling finds the plan of the calling code an E.164 number starts
// with (calling codes are prefix-free, at most three digits).
func planForCalling(digits string) (plan, bool) {
	for _, p := range plans {
		if strings.HasPrefix(digits, p.calling) {
			return p, true
		}
	}
	return plan{}, false
}

// number is a phone number as Lookup reads it. problem is a Lookup v2
// validation error, or "".
type number struct {
	e164, region, calling, national string
	international                   bool
	digits                          string
	problem                         string
}

var (
	hasLetter = regexp.MustCompile(`[A-Za-z]`)
	nonDigit  = regexp.MustCompile(`\D`)
)

// parseNumber reads a number in E.164 or in country's national form, the way
// Lookup v2 does for the countries in plans.
func parseNumber(raw, country string) number {
	if hasLetter.MatchString(raw) {
		return number{problem: "NOT_A_NUMBER"}
	}
	n := number{digits: nonDigit.ReplaceAllString(raw, ""), international: strings.HasPrefix(strings.TrimSpace(raw), "+")}
	var p plan
	if n.international {
		var ok bool
		if p, ok = planForCalling(n.digits); !ok {
			n.problem = "INVALID_COUNTRY_CODE"
			return n
		}
	} else {
		var ok bool
		if p, ok = planFor(country); !ok {
			n.problem = "INVALID_COUNTRY_CODE"
			return n
		}
	}
	nsn := n.digits
	if n.international {
		nsn = nsn[len(p.calling):]
	} else {
		// The trunk prefix goes only when what is left could be a number
		// ("1555550100" in the US is a ten-digit number, not a trunk 1).
		if p.trunk != "" && strings.HasPrefix(nsn, p.trunk) && len(nsn)-len(p.trunk) >= p.min {
			nsn = nsn[len(p.trunk):]
		}
		// A national number written with its calling code but no "+".
		if rest := strings.TrimPrefix(nsn, p.calling); len(nsn) > p.max && len(rest) >= p.min && len(rest) <= p.max {
			nsn = rest
		}
	}
	switch {
	case len(nsn) < p.min:
		n.problem = "TOO_SHORT"
		return n
	case len(nsn) > p.max:
		n.problem = "TOO_LONG"
		return n
	}
	n.region, n.calling = p.region, p.calling
	if p.calling == "1" {
		// Area code and exchange start 2-9.
		if nsn[0] < '2' || nsn[3] < '2' {
			n.problem = "INVALID_BUT_POSSIBLE"
			return n
		}
		n.region = nanpRegion(nsn[:3], country)
		n.national = "(" + nsn[:3] + ") " + nsn[3:6] + "-" + nsn[6:]
	} else {
		if p.trunk != "" && strings.HasPrefix(nsn, p.trunk) {
			n.problem = "INVALID_BUT_POSSIBLE"
			return n
		}
		n.national = formatNational(p, nsn)
	}
	n.e164 = "+" + p.calling + nsn
	return n
}

// nanpRegion is the member an area code belongs to; an area code none is
// known to have is the requested member's, or the US's.
func nanpRegion(areaCode, country string) string {
	if region, ok := nanpRegions[areaCode]; ok {
		return region
	}
	for _, region := range nanpRegions {
		if region == country {
			return country
		}
	}
	return "US"
}

func formatNational(p plan, nsn string) string {
	for _, f := range p.formats {
		leading, pattern, _ := strings.Cut(f, ":")
		if !strings.HasPrefix(nsn, leading) || strings.Count(pattern, "#") != len(nsn) {
			continue
		}
		var b strings.Builder
		i := 0
		for _, r := range pattern {
			if r == '#' {
				b.WriteByte(nsn[i])
				i++
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	return p.trunk + nsn
}
