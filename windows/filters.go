package windows

import (
	"encoding/hex"
	"strings"

	"github.com/flosch/pongo2/v6"
)

// templateFilters are the pongo2 filters used by the driver registry templates.
var templateFilters = map[string]pongo2.FilterFunction{
	"toHex": toHex,
}

// RegisterTemplateFilters registers the pongo2 filters required by the driver registry templates.
// It is safe to call more than once and replaces any existing filter with the same name.
func RegisterTemplateFilters() error {
	for name, fn := range templateFilters {
		var err error
		if pongo2.FilterExists(name) {
			err = pongo2.ReplaceFilter(name, fn)
		} else {
			err = pongo2.RegisterFilter(name, fn)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// toHex is a pongo2 filter which converts the provided value to a hex value understood by the Windows registry.
func toHex(in *pongo2.Value, param *pongo2.Value) (out *pongo2.Value, err *pongo2.Error) {
	dst := make([]byte, hex.EncodedLen(len(in.String())))
	hex.Encode(dst, []byte(in.String()))

	var builder strings.Builder

	for i := 0; i < len(dst); i += 2 {
		_, err := builder.Write(dst[i : i+2])
		if err != nil {
			return &pongo2.Value{}, &pongo2.Error{Sender: "filter:toHex", OrigError: err}
		}

		_, err = builder.WriteString(",00,")
		if err != nil {
			return &pongo2.Value{}, &pongo2.Error{Sender: "filter:toHex", OrigError: err}
		}
	}

	return pongo2.AsValue(strings.TrimSuffix(builder.String(), ",")), nil
}
