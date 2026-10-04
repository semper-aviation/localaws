package sqs

import (
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
)

// The rules SQS documents for a message; a send that breaks one fails there,
// so it fails here too.
// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/quotas-messages.html

const (
	maxAttributes      = 10
	maxAttributeName   = 256
	maxTokenLength     = 128 // MessageGroupId, MessageDeduplicationId
	tokenPunctuation   = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"
	allowedCharsReason = "#x9 | #xA | #xD | #x20 to #xD7FF | #xE000 to #xFFFD | #x10000 to #x10FFFF"
)

var (
	batchEntryID  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	attributeName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	decimalNumber = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
	minNumber     = new(big.Float).SetFloat64(1e-128)
	maxNumber     = new(big.Float).SetFloat64(1e126)
)

func errRange(param string, value int, reason string) *Error {
	return errInvalid(fmt.Sprintf("Value %d for parameter %s is invalid. Reason: %s", value, param, reason))
}

// validateSend checks what SQS checks before it looks at the queue.
func validateSend(in SendInput) error {
	if r, ok := firstDisallowed(in.Body); ok {
		return &Error{"InvalidMessageContents", "InvalidMessageContents",
			fmt.Sprintf("Invalid binary character '#x%X' was found in the message body, the set of allowed characters is %s", r, allowedCharsReason)}
	}
	if in.Delay != nil && (*in.Delay < 0 || *in.Delay > maxDelay) {
		return errRange("DelaySeconds", int(*in.Delay/time.Second), "Must be >= 0 and <= 900, if provided.")
	}
	for param, value := range map[string]string{"MessageGroupId": in.GroupID, "MessageDeduplicationId": in.DeduplicationID} {
		if value != "" && !validToken(value) {
			return errInvalid(fmt.Sprintf("Value %s for parameter %s is invalid. Reason: %s can only include alphanumeric and punctuation characters. 1 to 128 in length.", value, param, param))
		}
	}
	if err := validateAttributes(in.Attributes); err != nil {
		return err
	}
	for name, a := range in.SystemAttributes {
		if name != "AWSTraceHeader" {
			return errInvalid("Message system attribute name '" + name + "' is invalid.")
		}
		if a.DataType != "String" || a.StringValue == nil || *a.StringValue == "" {
			return errInvalid("Message system attribute 'AWSTraceHeader' must be a non-empty String.")
		}
	}
	return nil
}

// firstDisallowed finds a character outside the XML set SQS accepts in a
// body or a String attribute.
func firstDisallowed(s string) (rune, bool) {
	for _, r := range s {
		switch {
		case r == 0x9, r == 0xA, r == 0xD,
			r >= 0x20 && r <= 0xD7FF,
			r >= 0xE000 && r <= 0xFFFD,
			r >= 0x10000 && r <= 0x10FFFF:
		default:
			return r, true
		}
	}
	return 0, false
}

func validToken(s string) bool {
	if len(s) > maxTokenLength {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(tokenPunctuation, r)) {
			return false
		}
	}
	return true
}

// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-message-metadata.html
func validateAttributes(attrs map[string]Attribute) error {
	if len(attrs) > maxAttributes {
		return errInvalid(fmt.Sprintf("Number of message attributes [%d] exceeds the allowed maximum [%d].", len(attrs), maxAttributes))
	}
	for name, a := range attrs {
		lower := strings.ToLower(name)
		if len(name) > maxAttributeName || !attributeName.MatchString(name) ||
			strings.HasPrefix(lower, "aws.") || strings.HasPrefix(lower, "amazon.") ||
			strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
			return errInvalid("Message attribute name '" + name + "' is invalid.")
		}
		base, _, _ := strings.Cut(a.DataType, ".")
		if base != "String" && base != "Number" && base != "Binary" || len(a.DataType) > maxAttributeName {
			return errInvalid("The type of message (user) attribute '" + name + "' is invalid. You must use only the following supported type prefixes: Binary, Number, String.")
		}
		if _, bad := firstDisallowed(a.DataType); bad {
			return errInvalid("The type of message (user) attribute '" + name + "' contains invalid characters.")
		}
		empty := errInvalid("The message attribute '" + name + "' must contain non-empty message attribute value for message attribute type '" + a.DataType + "'.")
		if base == "Binary" {
			if len(a.BinaryValue) == 0 {
				return empty
			}
			continue
		}
		if a.StringValue == nil || *a.StringValue == "" {
			return empty
		}
		value := *a.StringValue
		if _, bad := firstDisallowed(value); bad {
			return errInvalid("The message attribute '" + name + "' contains invalid characters.")
		}
		if base == "Number" && !validNumber(value) {
			return errInvalid("Can't cast the value of message (user) attribute '" + name + "' to a number.")
		}
	}
	return nil
}

// validNumber: up to 38 significant digits, magnitude 10^-128 to 10^+126.
func validNumber(s string) bool {
	if !decimalNumber.MatchString(s) {
		return false
	}
	mantissa, _, _ := strings.Cut(strings.ToLower(strings.TrimLeft(s, "+-")), "e")
	digits := strings.Trim(strings.Replace(mantissa, ".", "", 1), "0")
	if len(digits) > 38 {
		return false
	}
	f, ok := new(big.Float).SetString(s)
	if !ok {
		return false
	}
	f.Abs(f)
	return f.Sign() == 0 || f.Cmp(minNumber) >= 0 && f.Cmp(maxNumber) <= 0
}

// messageSize is what counts toward the size limit: the body and every part
// of every attribute (system attributes don't count).
func messageSize(body string, attrs map[string]Attribute) int {
	size := len(body)
	for name, a := range attrs {
		size += len(name) + len(a.DataType) + len(a.BinaryValue)
		if a.StringValue != nil {
			size += len(*a.StringValue)
		}
	}
	return size
}
