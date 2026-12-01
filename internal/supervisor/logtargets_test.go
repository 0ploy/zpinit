package supervisor

import (
	"testing"

	"github.com/0ploy/zpinit/internal/config"
)

// The diff must treat rotation limits like every other pointer-typed
// setting: by effective value, so an unset limit equals its default.
func TestServicesEqual_RotationLimits(t *testing.T) {
	def, ten := config.DefaultLogMaxSize, 10
	a := config.Service{Name: "a", Command: []string{"x"}}
	b := a
	b.Log.MaxSize, b.Log.Backups = &def, &ten
	if !servicesEqual(a, b) {
		t.Error("unset limits should equal explicit defaults")
	}
	zero := config.ByteSize(0)
	b.Log.MaxSize = &zero
	if servicesEqual(a, b) {
		t.Error("max_size = 0 (rotation off) must differ from the default")
	}
}
