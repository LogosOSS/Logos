package main

import "logos.local/gateway/billingcounts"

func whisperFormat(op string, fields object, resolved string) string {
	return billingcounts.WhisperFormat(op, textOf(fields["model"]), resolved, textOf(fields["response_format"]), bodyStream(fields))
}
