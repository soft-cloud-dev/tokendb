package delegation

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

var (
	// ErrEmptyHandle is returned when a domain handle is empty after trimming.
	ErrEmptyHandle = errors.New("domain handle cannot be empty")
	// ErrInvalidHandle is returned when a domain handle violates DNS length, escape, or IDN syntax rules.
	ErrInvalidHandle = errors.New("invalid domain handle")

	idnaLookupProfile = idna.New(
		idna.MapForLookup(),
		idna.Transitional(false),
		idna.StrictDomainName(false),
		idna.VerifyDNSLength(true),
	)
)

// NormalizeHandle canonicalizes a domain handle (one or more DNS labels without TLD apex)
// consistently with awk/extract.awk and TokenDB IDN rules.
//
// - Trims ASCII whitespace and strips an optional trailing root dot.
// - Lowercases ASCII labels and validates [1..63] octet label lengths and <=255 wire length.
// - Preserves/canonicalizes RFC 1035 master-file escapes (\DDD / \X).
// - Converts UTF-8 IDN U-labels (with Unicode lowercasing + NFC) to Punycode A-labels (xn--...).
func NormalizeHandle(raw string) (string, error) {
	s := trimASCIIWhitespace(raw)
	if s == "" || s == "." {
		return "", ErrEmptyHandle
	}

	if strings.ContainsRune(s, '\\') {
		return normalizeMasterEscapedHandle(s)
	}

	if strings.HasSuffix(s, ".") {
		s = s[:len(s)-1]
	}
	if s == "" {
		return "", ErrEmptyHandle
	}

	if isFastASCIIHandle(s) {
		return normalizeFastASCII(s)
	}

	if !utf8.ValidString(s) {
		return "", fmt.Errorf("%w: invalid UTF-8", ErrInvalidHandle)
	}

	labels := strings.Split(s, ".")
	if len(labels) > 127 {
		return "", fmt.Errorf("%w: too many labels", ErrInvalidHandle)
	}

	outLabels := make([]string, len(labels))
	wireLen := 1 // root label
	for i, lbl := range labels {
		if lbl == "" {
			return "", fmt.Errorf("%w: empty label", ErrInvalidHandle)
		}
		normLbl, lblWireLen, err := normalizeSingleLabel(lbl)
		if err != nil {
			return "", err
		}
		wireLen += 1 + lblWireLen
		if wireLen > 255 {
			return "", fmt.Errorf("%w: wire name exceeds 255 octets", ErrInvalidHandle)
		}
		outLabels[i] = normLbl
	}

	return strings.Join(outLabels, "."), nil
}

func trimASCIIWhitespace(s string) string {
	start := 0
	for start < len(s) && isASCIIWS(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isASCIIWS(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isASCIIWS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\v' || b == '\f' || b == '\r' || b == '\n'
}

func isDNSLabelChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func isFastASCIIHandle(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !isDNSLabelChar(b) && b != '.' {
			return false
		}
	}
	return true
}

func normalizeFastASCII(s string) (string, error) {
	if len(s) > 253 {
		return "", fmt.Errorf("%w: exceeds 253 bytes", ErrInvalidHandle)
	}
	var b strings.Builder
	b.Grow(len(s))
	lblLen := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if lblLen == 0 {
				return "", fmt.Errorf("%w: empty label", ErrInvalidHandle)
			}
			lblLen = 0
			b.WriteByte('.')
			continue
		}
		lblLen++
		if lblLen > 63 {
			return "", fmt.Errorf("%w: label exceeds 63 bytes", ErrInvalidHandle)
		}
		if c >= 'A' && c <= 'Z' {
			c += 32
		}
		b.WriteByte(c)
	}
	if lblLen == 0 {
		return "", fmt.Errorf("%w: empty label", ErrInvalidHandle)
	}
	return b.String(), nil
}

func normalizeSingleLabel(lbl string) (string, int, error) {
	allASCII := true
	for i := 0; i < len(lbl); i++ {
		if lbl[i] >= utf8.RuneSelf {
			allASCII = false
			break
		}
	}
	if allASCII {
		if len(lbl) > 63 {
			return "", 0, fmt.Errorf("%w: label exceeds 63 octets", ErrInvalidHandle)
		}
		var out strings.Builder
		out.Grow(len(lbl))
		for i := 0; i < len(lbl); i++ {
			c := lbl[i]
			if c >= 'A' && c <= 'Z' {
				c += 32
			}
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
				out.WriteByte(c)
			} else {
				fmt.Fprintf(&out, "\\%03d", c)
			}
		}
		return out.String(), len(lbl), nil
	}

	// Non-ASCII UTF-8 IDN U-label: apply TokenDB Latin lowercasing + NFC + Punycode A-label.
	var low strings.Builder
	low.Grow(len(lbl))
	for _, r := range lbl {
		switch r {
		case 'İ': // U+0130 -> i + combining dot above
			low.WriteString("i\u0307")
		case 'ẞ': // U+1E9E -> ß
			low.WriteRune('ß')
		default:
			if r >= 'A' && r <= 'Z' {
				low.WriteRune(r + 32)
			} else {
				low.WriteRune(unicode.ToLower(r))
			}
		}
	}
	nfc := norm.NFC.String(low.String())
	asciiLbl, err := idnaLookupProfile.ToASCII(nfc)
	if err != nil {
		return "", 0, fmt.Errorf("%w: IDNA conversion failed for %q: %v", ErrInvalidHandle, lbl, err)
	}
	if len(asciiLbl) == 0 || len(asciiLbl) > 63 {
		return "", 0, fmt.Errorf("%w: IDNA label length out of range for %q", ErrInvalidHandle, lbl)
	}
	asciiLbl = strings.ToLower(asciiLbl)
	return asciiLbl, len(asciiLbl), nil
}

// normalizeMasterEscapedHandle mirrors parse_master_name_hex in awk/extract.awk.
func normalizeMasterEscapedHandle(source string) (string, error) {
	for i := 0; i < len(source); i++ {
		if source[i] > 127 {
			return "", fmt.Errorf("%w: non-ASCII byte with master-file escape", ErrInvalidHandle)
		}
	}

	var labels []string
	var cur strings.Builder
	lblOctets := 0
	idx := 0
	n := len(source)

	for idx < n {
		c := source[idx]
		if c == '\\' {
			idx++
			if idx >= n {
				return "", fmt.Errorf("%w: dangling escape", ErrInvalidHandle)
			}
			var oct byte
			if idx+2 < n &&
				source[idx] >= '0' && source[idx] <= '9' &&
				source[idx+1] >= '0' && source[idx+1] <= '9' &&
				source[idx+2] >= '0' && source[idx+2] <= '9' {
				v := int(source[idx]-'0')*100 + int(source[idx+1]-'0')*10 + int(source[idx+2]-'0')
				if v > 255 {
					return "", fmt.Errorf("%w: decimal escape > 255", ErrInvalidHandle)
				}
				oct = byte(v)
				idx += 3
			} else {
				oct = source[idx]
				idx++
			}
			writeNormalizedOctet(&cur, oct)
			lblOctets++
			if lblOctets > 63 {
				return "", fmt.Errorf("%w: label exceeds 63 octets", ErrInvalidHandle)
			}
			continue
		}
		if c == '.' {
			if idx == n-1 {
				idx++
				break
			}
			if lblOctets == 0 {
				return "", fmt.Errorf("%w: empty label", ErrInvalidHandle)
			}
			labels = append(labels, cur.String())
			cur.Reset()
			lblOctets = 0
			idx++
			continue
		}
		writeNormalizedOctet(&cur, c)
		lblOctets++
		if lblOctets > 63 {
			return "", fmt.Errorf("%w: label exceeds 63 octets", ErrInvalidHandle)
		}
		idx++
	}

	if lblOctets == 0 {
		return "", fmt.Errorf("%w: empty label", ErrInvalidHandle)
	}
	labels = append(labels, cur.String())

	wireLen := 1
	for _, l := range labels {
		// Each label contributes 1 length byte + decoded octet count; compute wire octets accurately.
		wireLen += 1 + escapedOctetCount(l)
	}
	if wireLen > 255 {
		return "", fmt.Errorf("%w: wire name exceeds 255 octets", ErrInvalidHandle)
	}
	return strings.Join(labels, "."), nil
}

func writeNormalizedOctet(b *strings.Builder, oct byte) {
	if oct >= 'A' && oct <= 'Z' {
		oct += 32
	}
	if (oct >= 'a' && oct <= 'z') || (oct >= '0' && oct <= '9') || oct == '_' || oct == '-' {
		b.WriteByte(oct)
	} else {
		fmt.Fprintf(b, "\\%03d", oct)
	}
}

func escapedOctetCount(normLbl string) int {
	cnt := 0
	for i := 0; i < len(normLbl); i++ {
		if normLbl[i] == '\\' && i+3 < len(normLbl) {
			i += 3
		}
		cnt++
	}
	return cnt
}
