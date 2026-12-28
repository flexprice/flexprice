package autoreply

import (
	"net/textproto"
	"testing"

	"github.com/stretchr/testify/assert"
)

func headers(kv ...string) textproto.MIMEHeader {
	h := textproto.MIMEHeader{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return h
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name    string
		headers textproto.MIMEHeader
		subject string
		want    bool
	}{
		{"gmail vacation responder", headers("Auto-Submitted", "auto-replied"), "Re: Invoice INV-1", true},
		{"auto-generated with params", headers("Auto-Submitted", "auto-generated; owner-email=x@y.com"), "Re: Invoice", true},
		{"auto-submitted no is a person", headers("Auto-Submitted", "no"), "Re: Invoice INV-1", false},
		{"auto-submitted No with comment", headers("Auto-Submitted", "No (manual)"), "Re: Invoice INV-1", false},
		{"exchange oof", headers("X-Auto-Response-Suppress", "DR, RN, NRN, OOF, AutoReply"), "Re: Invoice INV-1", true},
		{"exchange suppress all only", headers("X-Auto-Response-Suppress", "All"), "Re: Invoice INV-1", false},
		{"precedence bulk", headers("Precedence", "bulk"), "Re: Invoice INV-1", true},
		{"precedence auto_reply", headers("precedence", "Auto_Reply"), "Re: Invoice INV-1", true},
		{"precedence list is a person on a list", headers("Precedence", "list"), "Re: Invoice INV-1", false},
		{"x-autoreply", headers("X-Autoreply", "yes"), "Re: Invoice INV-1", true},
		{"dsn report with null return-path", headers("Return-Path", "<>", "Content-Type", "multipart/report; report-type=delivery-status; boundary=x"), "Re: Invoice", true},
		{"mailer-daemon with null return-path", headers("Return-Path", "<>", "From", "Mail Delivery System <MAILER-DAEMON@mx.example.com>"), "Re: Invoice", true},
		{"report with a real return-path", headers("Return-Path", "<ap@acme.com>", "Content-Type", "multipart/report; report-type=delivery-status"), "Re: Invoice", false},
		{"null return-path alone is not a dsn", headers("Return-Path", "<>", "From", "ap@acme.com"), "Re: Invoice", false},
		{"outlook automatic reply subject", headers(), "Automatic reply: Invoice INV-1 is overdue", true},
		{"out of office subject", headers(), "  OUT OF OFFICE: back Monday", true},
		{"undeliverable subject", headers(), "Undeliverable: Invoice INV-1", true},
		{"german subject", headers(), "Abwesenheitsnotiz: Rechnung", true},
		{"reply quoting out of office later", headers(), "Re: Out of office until Monday", false},
		{"human promise", headers("From", "ap@acme.com", "Return-Path", "<ap@acme.com>"), "Re: Invoice INV-1 is overdue", false},
		{"no headers at all", nil, "Re: Invoice INV-1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Detect(tc.headers, tc.subject))
		})
	}
}
