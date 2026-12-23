// Package autoreply tells machine-sent mail (out of office, vacation, bounces) from a person's reply, following
// RFC 3834 and the headers common mail systems set instead.
package autoreply

import (
	"net/mail"
	"net/textproto"
	"strings"
)

// subjectPrefixes start the subjects of common auto-replies and delivery reports, compared case-insensitively.
var subjectPrefixes = []string{
	"automatic reply:", "auto-reply:", "autoreply:", "auto reply:", "auto response:", "autoresponse:",
	"out of office", "out of the office", "ooo:", "abwesenheitsnotiz", "réponse automatique", "respuesta automática",
	"undeliverable:", "undelivered mail", "delivery status notification", "mail delivery failed",
	"delivery failure", "returned mail:", "failure notice",
}

// Detect reports whether a message with headers and subject was sent by a machine rather than a person.
func Detect(headers textproto.MIMEHeader, subject string) bool {
	return autoSubmitted(headers) || suppressesAutoReplies(headers) || bulkPrecedence(headers) ||
		autoreplyFlag(headers) || deliveryReport(headers) || autoSubject(subject)
}

// autoSubmitted is RFC 3834's Auto-Submitted header with any value but "no".
func autoSubmitted(h textproto.MIMEHeader) bool {
	for _, v := range h.Values("Auto-Submitted") {
		if v = token(v); v != "" && v != "no" {
			return true
		}
	}
	return false
}

// suppressesAutoReplies is Exchange's marker on its own out-of-office and auto-reply messages.
func suppressesAutoReplies(h textproto.MIMEHeader) bool {
	for _, v := range h.Values("X-Auto-Response-Suppress") {
		v = strings.ToLower(v)
		if strings.Contains(v, "oof") || strings.Contains(v, "autoreply") {
			return true
		}
	}
	return false
}

func bulkPrecedence(h textproto.MIMEHeader) bool {
	for _, v := range h.Values("Precedence") {
		switch token(v) {
		case "auto_reply", "bulk", "junk":
			return true
		}
	}
	return false
}

// autoreplyFlag covers the X-Autoreply and X-Autorespond headers older responders set instead of Auto-Submitted.
func autoreplyFlag(h textproto.MIMEHeader) bool {
	return h.Get("X-Autoreply") != "" || h.Get("X-Autorespond") != ""
}

// deliveryReport is a bounce: a null Return-Path with a delivery-status report or a mailer daemon as sender.
func deliveryReport(h textproto.MIMEHeader) bool {
	paths := h.Values("Return-Path")
	if len(paths) == 0 || strings.Trim(strings.TrimSpace(paths[0]), "<>") != "" {
		return false
	}
	if ct := strings.ToLower(h.Get("Content-Type")); strings.Contains(ct, "multipart/report") {
		return true
	}
	from, err := mail.ParseAddress(h.Get("From"))
	if err != nil {
		return false
	}
	local, _, _ := strings.Cut(strings.ToLower(from.Address), "@")
	return local == "mailer-daemon" || local == "postmaster"
}

func autoSubject(subject string) bool {
	s := strings.ToLower(strings.TrimSpace(subject))
	for _, p := range subjectPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// token is a header value's first token, lower-cased, without its parameters or comments.
func token(v string) string {
	v, _, _ = strings.Cut(v, ";")
	v, _, _ = strings.Cut(v, "(")
	return strings.ToLower(strings.TrimSpace(v))
}
