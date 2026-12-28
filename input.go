package trialset

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxConfigBytes   = 8 << 20
	maxManifestBytes = 128 << 20
	maxJSONLBytes    = 32 << 20
	maxLineBytes     = 1 << 20
)

// LoadConfig reads one configuration (up to 8 MiB). Omitting repeats selects
// one repeat; zero is invalid. Supply all four cost fields, including a zero
// fee. An echo profile may instead omit all four.
func LoadConfig(r io.Reader) (Config, error) {
	cfg := Config{Repeats: 1}
	if err := readDocument(r, maxConfigBytes, &cfg); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if _, err := checkConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadManifest reads one frozen plan (up to 128 MiB) and verifies its contents.
func LoadManifest(r io.Reader) (Manifest, error) {
	var m Manifest
	if err := readDocument(r, maxManifestBytes, &m); err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	if err := Validate(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// LoadCases reads one case per line, up to 1 MiB per line and 32 MiB total.
func LoadCases(r io.Reader) ([]Case, error) {
	cases, err := readRows[Case](r)
	if err != nil {
		return nil, fmt.Errorf("cases: %w", err)
	}
	if err := checkCases(cases); err != nil {
		return nil, err
	}
	return cases, nil
}

// LoadKeys reads one key per line under the same limits as LoadCases. Each
// case and scorer pair must be unique. An explicit empty reference is valid.
func LoadKeys(r io.Reader) ([]Key, error) {
	keys, err := readRows[Key](r)
	if err != nil {
		return nil, fmt.Errorf("keys: %w", err)
	}
	if err := checkKeys(keys); err != nil {
		return nil, err
	}
	return keys, nil
}

func checkKeys(keys []Key) error {
	type pair struct{ caseID, scorer string }
	seen := make(map[pair]bool, len(keys))
	for i, k := range keys {
		if !validLabel(k.CaseID) || !validLabel(k.Revision) || !validLabel(k.Scorer) || k.Reference == nil || !utf8.ValidString(*k.Reference) {
			return fmt.Errorf("key %d: expected case_id, revision, scorer and reference", i+1)
		}
		id := pair{k.CaseID, k.Scorer}
		if seen[id] {
			return fmt.Errorf("key %d: duplicate case_id and scorer", i+1)
		}
		seen[id] = true
	}
	return nil
}

func readDocument(r io.Reader, limit int64, dest any) error {
	if r == nil {
		return errors.New("missing input")
	}
	lr := &io.LimitedReader{R: r, N: limit + 1}
	err := json.UnmarshalRead(lr, dest, json.RejectUnknownMembers(true), strictInput)
	if lr.N == 0 {
		return fmt.Errorf("input exceeds %d bytes", limit)
	}
	return inputError(err)
}

func readRows[T any](r io.Reader) ([]T, error) {
	if r == nil {
		return nil, errors.New("missing input")
	}
	lr := &io.LimitedReader{R: r, N: maxJSONLBytes + 1}
	s := bufio.NewScanner(lr)
	s.Buffer(nil, maxLineBytes+2) // room for CRLF
	var rows []T
	for s.Scan() {
		if len(rows) == maxJobs || len(s.Bytes()) > maxLineBytes || lr.N == 0 {
			return nil, fmt.Errorf("line %d: input limit exceeded", len(rows)+1)
		}
		var row T
		if err := json.Unmarshal(s.Bytes(), &row, json.RejectUnknownMembers(true), strictInput); err != nil {
			return nil, fmt.Errorf("line %d: %w", len(rows)+1, inputError(err))
		}
		rows = append(rows, row)
	}
	if err := s.Err(); err != nil {
		return nil, fmt.Errorf("line %d: %w", len(rows)+1, err)
	}
	if len(rows) == 0 {
		return nil, errors.New("empty input")
	}
	return rows, nil
}

type inputTemperature float64

// Compare the decimal before rounding: a value just above 2 can round to 2,
// and a nonzero temperature must not silently become an explicit zero.
func (t *inputTemperature) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	if d.PeekKind() != '0' {
		return errInputTemperature
	}
	token, err := d.ReadToken()
	if err != nil {
		return err
	}
	mantissa, exponent := token.String(), "0"
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		mantissa, exponent = mantissa[:i], mantissa[i+1:]
	}
	whole, fraction, _ := strings.Cut(strings.TrimPrefix(mantissa, "-"), ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		zero, err := token.Float()
		*t = inputTemperature(zero)
		return err
	}
	// Normalize to one digit before the point. A larger exponent than int32
	// can hold cannot be offset by any mantissa within the document limits.
	exp, err := strconv.ParseInt(exponent, 10, 32)
	if err != nil || mantissa[0] == '-' {
		return errInputTemperature
	}
	exp += int64(len(digits) - len(fraction) - 1)
	digits = strings.TrimRight(digits, "0")
	if exp > 0 || (exp == 0 && digits > "2") {
		return errInputTemperature
	}
	f, err := strconv.ParseFloat(digits[:1]+"."+digits[1:]+"e"+strconv.FormatInt(exp, 10), 64)
	if err != nil || f == 0 {
		return errInputTemperature
	}
	*t = inputTemperature(f)
	return nil
}

// JSON null normally clears even a scalar in Go. Reject it throughout these
// schemas, and bound arrays during decoding, before allocating the full slice.
var strictInput = json.WithUnmarshalers(json.UnmarshalFromFunc(func(d *jsontext.Decoder, dest any) error {
	if d.PeekKind() == 'n' {
		return errInputNull
	}
	if kind, n := d.StackIndex(d.StackDepth()); kind == '[' {
		_, message := dest.(*Message)
		if n >= maxJobs || (message && n >= 128) {
			return errInputArray
		}
	}
	switch v := dest.(type) {
	case *Profile:
		// Track cost presence independently of value and check temperature
		// before converting to the public profile type.
		type profile Profile
		var fields struct {
			profile
			Temperature *inputTemperature `json:"temperature"`
			Cap         *int64            `json:"cap"`
			InputPrice  *int64            `json:"input_price"`
			OutputPrice *int64            `json:"output_price"`
			Fee         *int64            `json:"fee"`
		}
		if err := json.UnmarshalDecode(d, &fields); err != nil {
			return err
		}
		*v = Profile(fields.profile)
		v.Temperature = (*float64)(fields.Temperature)
		if v.Protocol == Echo && fields.Cap == nil && fields.InputPrice == nil && fields.OutputPrice == nil && fields.Fee == nil {
			return nil
		}
		if fields.Cap == nil || fields.InputPrice == nil || fields.OutputPrice == nil || fields.Fee == nil {
			return errInputCosts
		}
		v.Cap, v.InputPrice, v.OutputPrice, v.Fee = *fields.Cap, *fields.InputPrice, *fields.OutputPrice, *fields.Fee
		return nil
	case *Job:
		// A missing reserve must fail comparison even on a zero-cost job.
		type job Job
		v.Reserve = -1
		return json.UnmarshalDecode(d, (*job)(v))
	}
	return errors.ErrUnsupported
}))

var (
	errInputNull        = errors.New("null is not allowed")
	errInputArray       = errors.New("too many array elements")
	errInputCosts       = errors.New("expected cap, input_price, output_price and fee")
	errInputTemperature = errors.New("temperature must be a number in [0, 2] without underflow")
)

// Avoid including private input values or unrecognized field names in errors.
func inputError(err error) error {
	if err == nil {
		return nil
	}
	var semantic *json.SemanticError
	var syntax *jsontext.SyntacticError
	switch {
	case errors.As(err, &semantic):
		for _, reason := range []error{errInputNull, errInputArray, errInputCosts, errInputTemperature, json.ErrUnknownName} {
			if errors.Is(err, reason) {
				return fmt.Errorf("byte %d: %w", semantic.ByteOffset, reason)
			}
		}
		return fmt.Errorf("byte %d: invalid value for schema", semantic.ByteOffset)
	case errors.As(err, &syntax):
		return fmt.Errorf("byte %d: invalid JSON", syntax.ByteOffset)
	default:
		return err
	}
}
