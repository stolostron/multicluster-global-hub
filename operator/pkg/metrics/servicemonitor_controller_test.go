package metrics

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
)

// mapperOnlyManager panics if anything but the RESTMapper is used, e.g. to start an informer.
type mapperOnlyManager struct {
	ctrl.Manager
	mapper meta.RESTMapper
}

func (m mapperOnlyManager) GetRESTMapper() meta.RESTMapper { return m.mapper }

type failingMapper struct {
	meta.RESTMapper
	err error
}

func (m failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func TestAddServiceMonitorControllerNotServed(t *testing.T) {
	notServed := meta.NewDefaultRESTMapper(nil)
	require.NoError(t, AddServiceMonitorController(mapperOnlyManager{mapper: notServed}, "ns"))

	discoveryErr := errors.New("discovery failed")
	require.ErrorIs(t, AddServiceMonitorController(
		mapperOnlyManager{mapper: failingMapper{err: discoveryErr}}, "ns",
	), discoveryErr)
}
