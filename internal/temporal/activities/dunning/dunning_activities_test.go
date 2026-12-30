package dunning

import (
	"reflect"
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/assert"
)

// The workflow calls activities by name, so every name must be a method here.
func TestActivityNamesMatchMethods(t *testing.T) {
	typ := reflect.TypeOf(&DunningActivities{})
	for _, name := range []string{
		models.ActivityDunningLoadInvoice, models.ActivityDunningStageDraft, models.ActivityDunningQueueSend,
		models.ActivityDunningMarkPromiseMissed, models.ActivityDunningPauseServices, models.ActivityDunningProject,
	} {
		_, ok := typ.MethodByName(name)
		assert.True(t, ok, name)
	}
}
