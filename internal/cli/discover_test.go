package cli

import (
	"context"
	"slices"
	"testing"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
)

type listsAndroid struct{ listed *[]string }

func (listsAndroid) FindBinary(func(string) string, string) (string, error) { return "/adb", nil }
func (l listsAndroid) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	*l.listed = append(*l.listed, "android")
	return map[string]adb.DeviceInfo{"PHONE": {State: "device"}}, nil
}
func (listsAndroid) QueryEmulatorAVD(context.Context, string, string, string) string { return "" }

type listsIOS struct{ listed *[]string }

func (listsIOS) FindXcrun(func(string) string) (string, error) { return "/xcrun", nil }
func (l listsIOS) ListSimulators(context.Context, string, string) (map[string]ios.SimulatorInfo, error) {
	*l.listed = append(*l.listed, "ios")
	return nil, nil
}
func (l listsIOS) ListPhysicalDevices(context.Context, string) (map[string]ios.PhysicalDeviceInfo, error) {
	return nil, nil
}

// To list Apple devices starts two xcrun tools, about a second on a real Mac.
// Who asks for the devices of one platform does not wait for the other's.
func TestDiscoveryListsOnlyThePlatformAskedFor(t *testing.T) {
	for p, want := range map[lend.PlatformFilter][]string{
		lend.PlatformFilterAndroid: {"android"},
		lend.PlatformFilterIOS:     {"ios"},
		lend.PlatformFilterAll:     {"android", "ios"},
	} {
		var listed []string
		env := &registry.Env{
			Home: t.TempDir(), Cwd: t.TempDir(), Getenv: func(string) string { return "" }, Environ: func() []string { return nil },
			Services: cliServices{adb: listsAndroid{&listed}, ios: listsIOS{&listed}},
		}
		if _, err := discoverLendDevices(t.Context(), env, lend.Config{}, "1", p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
		if !slices.Equal(listed, want) {
			t.Errorf("%s listed %v, want %v", p, listed, want)
		}
	}
}
