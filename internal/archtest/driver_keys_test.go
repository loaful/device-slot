package archtest

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"reflect"
	"testing"

	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestDriverSeamCarriesNoKeysOrDialer keeps Layer 3 drivers off the
// lease's keys and the broker (v0.9.0 spec §4): what a driver is handed
// exposes neither in any exported field.
func TestDriverSeamCarriesNoKeysOrDialer(t *testing.T) {
	forbidden := map[reflect.Type]string{
		reflect.TypeFor[tunnel.HostAuth]():    "tunnel.HostAuth",
		reflect.TypeFor[tunnel.CallerAuth]():  "tunnel.CallerAuth",
		reflect.TypeFor[lend.LeaseConfig]():   "lend.LeaseConfig",
		reflect.TypeFor[lend.LeaseOpener]():   "lend.LeaseOpener",
		reflect.TypeFor[ed25519.PrivateKey](): "ed25519.PrivateKey",
		reflect.TypeFor[ecdh.PrivateKey]():    "ecdh.PrivateKey",
	}
	for _, root := range []reflect.Type{
		reflect.TypeFor[hostcap.ServeSpec](),
		reflect.TypeFor[adbcap.HostSessionOptions](),
		reflect.TypeFor[adbcap.RemoteSessionOptions](),
		reflect.TypeFor[ioscap.HostSessionOptions](),
		reflect.TypeFor[ioscap.RemoteSessionOptions](),
	} {
		var walk func(path string, ty reflect.Type, depth int)
		walk = func(path string, ty reflect.Type, depth int) {
			for ty.Kind() == reflect.Pointer || ty.Kind() == reflect.Slice {
				ty = ty.Elem()
			}
			if name, bad := forbidden[ty]; bad {
				t.Errorf("%s exposes %s to the driver", path, name)
				return
			}
			if ty.Kind() != reflect.Struct || depth > 3 {
				return
			}
			for i := range ty.NumField() {
				f := ty.Field(i)
				if !f.IsExported() {
					continue
				}
				walk(path+"."+f.Name, f.Type, depth+1)
			}
		}
		walk(root.String(), root, 0)
	}
}
