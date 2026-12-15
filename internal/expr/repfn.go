package expr

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// exprRepFn and its helpers are ported from github.com/k1LoW/expand v0.16.7 (ExprRepFn), evaluating with evalExpr
// instead of expr.Eval. They produce the same output as expand.ExprRepFn.
// WHY not expand.ExprRepFn. It calls expr.Eval, which cannot disable shadowedBuiltins, so merge() in {{ }}
// would call expr's built-in instead of runn's.
func exprRepFn(delimStart, delimEnd string, env any) func(string) (string, error) {
	const strDQuote = `"`
	return func(in string) (_ string, err error) {
		if !strings.Contains(in, delimStart) {
			return unescapeDelims(delimStart, delimEnd, in), nil
		}

		if strings.Count(in, strDQuote) >= 2 {
			var oldnew []string
			dds := fmt.Sprintf("%s%s", strDQuote, delimStart)
			dde := fmt.Sprintf("%s%s", delimEnd, strDQuote)
			matches := substrWithDelims(dds, dde, in)
			for _, m := range matches {
				oldnew = append(oldnew, m[0], fmt.Sprintf("%s%s%s", delimStart, m[1], delimEnd))
			}
			rep := strings.NewReplacer(oldnew...)
			in = rep.Replace(in)
		}

		matches := substrWithDelims(delimStart, delimEnd, in)
		var oldnew []string
		for _, m := range matches {
			o, err := evalExpr(m[1], env)
			if err != nil {
				return in, err
			}
			var s string
			switch v := o.(type) {
			case string:
				// Stringify only one expression.
				stat := numberStat(v)
				if strings.TrimSpace(in) == m[0] && stat.isNum {
					s = fmt.Sprintf("%q", v)
				} else if strings.TrimSpace(in) == m[0] && (v == "true" || v == "false") {
					s = fmt.Sprintf("%q", v)
				} else {
					s = v
				}
			case int64:
				s = strconv.Itoa(int(v))
			case uint64:
				s = fmt.Sprintf("%d", v)
			case float64:
				s = strconv.FormatFloat(v, 'f', -1, 64)
			case int:
				s = strconv.Itoa(v)
			case bool:
				s = strconv.FormatBool(v)
			case map[string]any, []any:
				bytes, err := json.Marshal(v)
				if err != nil {
					return in, err
				} else {
					s = string(bytes)
				}
			default:
				s = ""
			}
			oldnew = append(oldnew, m[0], s)
		}
		rep := strings.NewReplacer(oldnew...)
		return unescapeDelims(delimStart, delimEnd, rep.Replace(in)), nil
	}
}

func substrWithDelims(delimStart, delimEnd, in string) [][]string {
	var matches [][]string
	i := 0
	for {
		in = in[i:]
		m, c := trySubstr(delimStart, delimEnd, in)
		if c < 0 {
			break
		}
		matches = append(matches, m)
		i = c
	}
	return matches
}

func trySubstr(delimStart, delimEnd, in string) ([]string, int) {
	if delimStart == delimEnd {
		if strings.Count(in, delimStart) < 2 {
			return nil, -1
		}
	}
	si := strings.Index(in, delimStart)
	if si < 0 {
		return nil, -1
	}
	e := strings.Index(in[si+len(delimStart):], delimEnd)
	if e < 0 {
		return nil, -1
	}
	se := e + si + len(delimStart)
	if si >= se {
		return nil, -1
	}
	wd := in[si : se+len(delimEnd)]
	id := strings.TrimSuffix(strings.TrimPrefix(wd, delimStart), delimEnd)
	return []string{wd, id}, se + len(delimEnd)
}

func unescapeDelims(delimStart, delimEnd, in string) string {
	const (
		eeStartRep = "__E_E_DELIM_START__" //
		eeEndRep   = "__E_E_DELIM_END__"
	)

	// Detect if the input is double quoted, huristically.
	var doubleQuoted bool
	if strings.HasPrefix(strings.TrimSpace(in), `"`) && strings.HasSuffix(strings.TrimSpace(in), `"`) {
		doubleQuoted = true
	}
	escapedDelimStart := escapeDelim(delimStart, doubleQuoted)
	escapedDelimEnd := escapeDelim(delimEnd, doubleQuoted)
	escapedescapedDelimStart := fmt.Sprintf("\\%s", escapedDelimStart)
	if doubleQuoted {
		escapedescapedDelimStart = fmt.Sprintf("\\\\%s", escapedDelimStart)
	}
	escapedescapedDelimEnd := fmt.Sprintf("\\%s", escapedDelimEnd)
	if doubleQuoted {
		escapedescapedDelimEnd = fmt.Sprintf("\\\\%s", escapedDelimEnd)
	}
	rep := strings.NewReplacer(escapedescapedDelimStart, eeStartRep, escapedescapedDelimEnd, eeEndRep, escapedDelimStart, delimStart, escapedDelimEnd, delimEnd)
	rep2 := strings.NewReplacer(eeStartRep, escapedDelimStart, eeEndRep, escapedDelimEnd)
	return rep2.Replace(rep.Replace(in))
}

func escapeDelim(delim string, doubleQuoted bool) string {
	prefix := "\\"
	if doubleQuoted {
		prefix = "\\\\"
	}
	var b strings.Builder
	for _, r := range delim {
		b.WriteString(prefix)
		b.WriteRune(r)
	}
	return b.String()
}

// Copy from go-yaml/token/token.go.
type numType int

const (
	numTypeNone numType = iota
	numTypeBinary
	numTypeOctet
	numTypeHex
	numTypeFloat
)

type numStat struct {
	isNum bool
	typ   numType
}

func numberStat(str string) *numStat {
	stat := &numStat{}
	if str == "" {
		return stat
	}
	if str == "-" || str == "." || str == "+" || str == "_" {
		return stat
	}
	if str[0] == '_' {
		return stat
	}
	dotFound := false
	isNegative := false
	isExponent := false
	if str[0] == '-' {
		isNegative = true
	}
	for idx, c := range str {
		switch c {
		case 'x':
			if (isNegative && idx == 2) || (!isNegative && idx == 1) {
				continue
			}
		case 'o':
			if (isNegative && idx == 2) || (!isNegative && idx == 1) {
				continue
			}
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			continue
		case 'a', 'b', 'c', 'd', 'e', 'f', 'A', 'B', 'C', 'D', 'E', 'F':
			if (len(str) > 2 && str[0] == '0' && str[1] == 'x') ||
				(len(str) > 3 && isNegative && str[1] == '0' && str[2] == 'x') {
				// hex number
				continue
			}
			if c == 'b' && ((isNegative && idx == 2) || (!isNegative && idx == 1)) {
				// binary number
				continue
			}
			if (c == 'e' || c == 'E') && dotFound {
				// exponent
				isExponent = true
				continue
			}
		case '.':
			if dotFound {
				// multiple dot
				return stat
			}
			dotFound = true
			continue
		case '-':
			if idx == 0 || isExponent {
				continue
			}
		case '+':
			if idx == 0 || isExponent {
				continue
			}
		case '_':
			continue
		}
		return stat
	}
	stat.isNum = true
	switch {
	case dotFound:
		stat.typ = numTypeFloat
	case strings.HasPrefix(str, "0b") || strings.HasPrefix(str, "-0b"):
		stat.typ = numTypeBinary
	case strings.HasPrefix(str, "0x") || strings.HasPrefix(str, "-0x"):
		stat.typ = numTypeHex
	case strings.HasPrefix(str, "0o") || strings.HasPrefix(str, "-0o"):
		stat.typ = numTypeOctet
	case (len(str) > 1 && str[0] == '0') || (len(str) > 1 && str[0] == '-' && str[1] == '0'):
		stat.typ = numTypeOctet
	}
	return stat
}
