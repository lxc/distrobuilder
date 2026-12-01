package windows

import (
	"testing"

	"github.com/flosch/pongo2/v6"
	"github.com/stretchr/testify/require"
)

func TestRegisterTemplateFilters(t *testing.T) {
	// Calling twice must not fail, including over a filter registered by someone else.
	require.NoError(t, RegisterTemplateFilters())
	require.NoError(t, RegisterTemplateFilters())

	tpl, err := pongo2.FromString(`{{ "viosock.inf"|toHex }}`)
	require.NoError(t, err)

	out, err := tpl.Execute(nil)
	require.NoError(t, err)
	require.Equal(t, "76,00,69,00,6f,00,73,00,6f,00,63,00,6b,00,2e,00,69,00,6e,00,66,00", out)
}

func TestDriverTemplatesParse(t *testing.T) {
	require.NoError(t, RegisterTemplateFilters())

	for name, info := range Drivers {
		for _, tpl := range []string{info.DriversRegistry, info.SystemRegistry, info.SystemRegistryDrivers, info.SystemRegistryLegacy, info.SoftwareRegistry} {
			if tpl == "" {
				continue
			}

			_, err := pongo2.FromString(tpl)
			require.NoError(t, err, name)
		}
	}
}
