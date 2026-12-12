package email

import (
	"regexp"
	"strings"
)

// Where sender-authentication results came from.
const (
	// AuthSourceSES is the SES receipt verdicts in the SNS notification,
	// which AWS signs.
	AuthSourceSES = "ses"
	// AuthSourceHeader is an Authentication-Results header (RFC 8601).
	AuthSourceHeader = "authentication-results"
)

// SenderAuthentication holds the sender-authentication results for an
// inbound message, as the receiving side reported them. Result values are
// lower-cased ("pass", "fail", "softfail", "none", ...); "" means the
// method was not reported.
//
// Which results count (EvaluateSenderAuthentication): SES verdicts always;
// an Authentication-Results header only when its authserv-id is on the
// configured trusted list, so with no list set, header results never pass.
type SenderAuthentication struct {
	Source string
	// AuthservID is the name at the start of the header (header source only).
	AuthservID string
	SPF        string
	// SPFDomain is the smtp.mailfrom (or smtp.helo) domain.
	SPFDomain string
	DKIM      string
	// DKIMDomains are the d= (or i=) domains of the passing signatures.
	DKIMDomains []string
	DMARC       string
	// DMARCDomain is header.from.
	DMARCDomain string
}

// AuthResult is the verdict of EvaluateSenderAuthentication.
type AuthResult string

const (
	// AuthPass means the sender is proven for the From domain.
	AuthPass AuthResult = "pass"
	// AuthFail means the results are trusted but do not prove the sender,
	// or are missing.
	AuthFail AuthResult = "fail"
	// AuthNotConfigured means header results (Postmark, Mailgun, IMAP) with
	// no trusted authserv-id configured: nothing says which
	// Authentication-Results header our own side wrote, so none is trusted.
	AuthNotConfigured AuthResult = "not_configured"
)

var (
	authMethodPattern   = regexp.MustCompile(`(?is)^([a-z0-9_-]+)\s*=\s*([a-z0-9_-]+)(.*)$`)
	authPropertyPattern = regexp.MustCompile(`(?i)([a-z]+\.[a-z0-9_-]+)\s*=\s*("[^"]*"|[^\s;]+)`)
	dkimDomainPattern   = regexp.MustCompile(`(?i)(?:^|;)\s*d\s*=\s*([^;\s]+)`)
)

// ParseAuthenticationResults parses one Authentication-Results header value
// (RFC 8601). It returns nil for an empty value.
//
// Only pass the first such header on the message: the receiving server
// adds its own at the top, and anything below it came with the message and
// could have been written by the sender. Even the first one is trusted only
// once its authserv-id is configured (EvaluateSenderAuthentication), because
// not every provider adds a header of its own.
func ParseAuthenticationResults(header string) *SenderAuthentication {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	parts := strings.Split(stripHeaderComments(header), ";")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	result := &SenderAuthentication{Source: AuthSourceHeader}
	if fields := strings.Fields(parts[0]); len(fields) > 0 {
		result.AuthservID = strings.ToLower(fields[0])
	}
	dkimPassed := false
	for _, part := range parts[1:] {
		m := authMethodPattern.FindStringSubmatch(part)
		if m == nil {
			continue
		}
		method := strings.ToLower(m[1])
		value := strings.ToLower(m[2])
		props := authProperties(m[3])
		switch method {
		case "spf":
			if result.SPF == "" {
				result.SPF = value
				result.SPFDomain = domainOf(firstNonEmpty(props["smtp.mailfrom"], props["smtp.helo"]))
			}
		case "dkim":
			// A message can carry several signatures; any one that passes
			// counts, and its domain is what alignment checks.
			if value == "pass" {
				if d := domainOf(firstNonEmpty(props["header.d"], props["header.i"])); d != "" && !containsString(result.DKIMDomains, d) {
					result.DKIMDomains = append(result.DKIMDomains, d)
				}
				result.DKIM = "pass"
				dkimPassed = true
			} else if result.DKIM == "" && !dkimPassed {
				result.DKIM = value
			}
		case "dmarc":
			if result.DMARC == "" {
				result.DMARC = value
				result.DMARCDomain = domainOf(props["header.from"])
			}
		}
	}
	return result
}

// SenderAuthenticationFromSES builds results from an SES receipt
// (receipt.spfVerdict.status and so on). SES signs the SNS notification, so
// these verdicts are trusted. It returns nil when the receipt has none.
//
// SES reports verdicts without domains. The SPF domain is taken from the
// envelope sender (mail.source). A DKIM domain is recorded only when the
// message carries exactly one DKIM-Signature, so the passing signature is
// known to be that one.
func SenderAuthenticationFromSES(receipt map[string]interface{}, envelopeFrom string, dkimSignatures []string) *SenderAuthentication {
	status := func(key string) string {
		verdict, _ := receipt[key].(map[string]interface{})
		s, _ := verdict["status"].(string)
		return strings.ToLower(s)
	}
	spf, dkim, dmarc := status("spfVerdict"), status("dkimVerdict"), status("dmarcVerdict")
	if spf == "" && dkim == "" && dmarc == "" {
		return nil
	}
	var dkimDomains []string
	if dkim == "pass" && len(dkimSignatures) == 1 {
		if m := dkimDomainPattern.FindStringSubmatch(dkimSignatures[0]); m != nil {
			dkimDomains = append(dkimDomains, strings.ToLower(strings.TrimRight(m[1], ".")))
		}
	}
	return &SenderAuthentication{
		Source:      AuthSourceSES,
		SPF:         spf,
		SPFDomain:   domainOf(envelopeFrom),
		DKIM:        dkim,
		DKIMDomains: dkimDomains,
		DMARC:       dmarc,
	}
}

// HeaderField is one header line: its name and its (unfolded) value.
type HeaderField struct {
	Name  string
	Value string
}

// SenderAuthenticationFromHeaders finds the first Authentication-Results
// header in an ordered list (top of the message first) and parses it.
func SenderAuthenticationFromHeaders(ordered []HeaderField) *SenderAuthentication {
	for _, h := range ordered {
		if strings.EqualFold(strings.TrimSpace(h.Name), "Authentication-Results") {
			return ParseAuthenticationResults(h.Value)
		}
	}
	return nil
}

// EvaluateSenderAuthentication judges the sender of a message.
//
// SES receipt verdicts come from Amazon in a signed notification and are
// always used. An Authentication-Results header is trusted only when
// trustedAuthservIDs (lower-cased) is set and names the header's
// authserv-id: a provider that adds no header of its own would otherwise
// pass on a header the sender wrote. With the list empty, header results
// (and missing results) give AuthNotConfigured.
//
// Passing means DMARC passed (for the From domain, when the result names
// one), or SPF and DKIM both passed with domains aligned to the From domain
// (equal, or a subdomain of it).
func EvaluateSenderAuthentication(a *SenderAuthentication, fromDomain string, trustedAuthservIDs []string) AuthResult {
	if a != nil && a.Source == AuthSourceSES && a.SPF == "" && a.DKIM == "" && a.DMARC == "" {
		// An SES notification without receipt verdicts: the receipt rule
		// does not check senders.
		return AuthNotConfigured
	}
	if a == nil || a.Source != AuthSourceSES {
		if len(trustedAuthservIDs) == 0 {
			return AuthNotConfigured
		}
		if a == nil || !containsString(trustedAuthservIDs, strings.ToLower(a.AuthservID)) {
			return AuthFail
		}
	}
	if senderResultsPass(a, fromDomain) {
		return AuthPass
	}
	return AuthFail
}

func senderResultsPass(a *SenderAuthentication, fromDomain string) bool {
	fromDomain = strings.ToLower(strings.TrimSpace(fromDomain))
	if fromDomain == "" {
		return false
	}
	if a.DMARC == "pass" {
		return a.DMARCDomain == "" || DomainsAligned(a.DMARCDomain, fromDomain)
	}
	if a.SPF != "pass" || a.DKIM != "pass" {
		return false
	}
	if a.SPFDomain == "" || !DomainsAligned(a.SPFDomain, fromDomain) {
		return false
	}
	for _, d := range a.DKIMDomains {
		if DomainsAligned(d, fromDomain) {
			return true
		}
	}
	return false
}

// DomainsAligned reports whether an authenticated domain is the From domain
// or a subdomain of it. This is DMARC's relaxed mode for the common case,
// without the public suffix list.
func DomainsAligned(authenticatedDomain, fromDomain string) bool {
	a := strings.ToLower(strings.TrimRight(strings.TrimSpace(authenticatedDomain), "."))
	f := strings.ToLower(strings.TrimRight(strings.TrimSpace(fromDomain), "."))
	return a != "" && f != "" && (a == f || strings.HasSuffix(a, "."+f))
}

// domainOf returns the domain part of an address, "@domain", or a bare
// domain, lower-cased; "" when there is none.
func domainOf(value string) string {
	value = strings.Trim(value, " \t\"<>")
	if value == "" {
		return ""
	}
	if at := strings.LastIndexByte(value, '@'); at >= 0 {
		value = value[at+1:]
	}
	return strings.ToLower(strings.TrimRight(value, "."))
}

// authProperties maps ptype.property to value, e.g. header.d => example.com.
// The first value of a property wins.
func authProperties(text string) map[string]string {
	props := map[string]string{}
	for _, m := range authPropertyPattern.FindAllStringSubmatch(text, -1) {
		key := strings.ToLower(m[1])
		if _, seen := props[key]; !seen {
			props[key] = strings.Trim(m[2], `"`)
		}
	}
	return props
}

// stripHeaderComments removes RFC 5322 comments, e.g. "(sender IP is
// 192.0.2.1)", leaving quoted strings alone.
func stripHeaderComments(value string) string {
	var out strings.Builder
	depth := 0
	quoted := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\\' && i+1 < len(value) {
			if depth == 0 {
				out.WriteByte(c)
				out.WriteByte(value[i+1])
			}
			i++
			continue
		}
		switch {
		case c == '"' && depth == 0:
			quoted = !quoted
		case !quoted && c == '(':
			depth++
			continue
		case !quoted && c == ')' && depth > 0:
			depth--
			continue
		}
		if depth == 0 {
			out.WriteByte(c)
		}
	}
	return out.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func containsString(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}
