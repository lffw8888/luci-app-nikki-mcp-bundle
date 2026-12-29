package main

import (
	"net/url"
	"regexp"
	"strings"
)

// Redaction: subscription URLs, secrets and passwords must never leave
// through a tool result or log line.

var sensitiveKeyRe = regexp.MustCompile(`(?i)(password|passwd|secret|token|api[_-]?key|authorization)`)

// maskURL keeps only scheme and host: https://example.com/***
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "***"
	}
	return u.Scheme + "://" + u.Host + "/***"
}

func isURLValue(v string) bool {
	return strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://")
}

// redactOption returns a safe rendering of one UCI option value.
func redactOption(sectionType, key, value string) string {
	if sensitiveKeyRe.MatchString(key) {
		return "***"
	}
	if sectionType == "subscription_header" && key == "value" {
		return "***"
	}
	if key == "url" || key == "info_url" || isURLValue(value) && strings.Contains(value, "?") {
		return maskURL(value)
	}
	if isURLValue(value) && (strings.Contains(key, "url") || sectionType == "subscription") {
		return maskURL(value)
	}
	return value
}

var (
	urlInTextRe    = regexp.MustCompile(`https?://[^\s'"<>]+`)
	secretKVRe     = regexp.MustCompile(`(?i)(secret|password|passwd|token|api[_-]?key)(\s*[:=]\s*)[^\s,;'"\]]+`)
	bearerRe       = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-+/=]+`)
)

// redactText scrubs URLs (keeping host), secret assignments and bearer tokens.
func redactText(s string) string {
	s = urlInTextRe.ReplaceAllStringFunc(s, func(m string) string {
		// Keep plain host-only URLs (e.g. dashboard links) readable.
		u, err := url.Parse(m)
		if err != nil || u.Host == "" {
			return "***"
		}
		if (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.User == nil {
			return m
		}
		return maskURL(m)
	})
	s = secretKVRe.ReplaceAllString(s, "${1}${2}***")
	s = bearerRe.ReplaceAllString(s, "${1}***")
	return s
}
