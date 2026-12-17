package config

import (
	"context"

	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/stolostron/multicluster-global-hub/operator/api/operator/v1alpha4"
)

const (
	OLMVersionV0 = "v0"
	OLMVersionV1 = "v1"
)

type OperatorConfig struct {
	MetricsAddress            string
	MetricsCertDir            string
	MetricsInsecureLoopback   bool
	ProbeAddress              string
	PodNamespace              string
	LeaderElection            bool
	EnablePprof               bool
	TransportFailureThreshold int
	OLMVersion                string
}

type ControllerOption struct {
	KubeClient            kubernetes.Interface
	OperatorConfig        *OperatorConfig
	Ctx                   context.Context
	Manager               manager.Manager
	MulticlusterGlobalHub *v1alpha4.MulticlusterGlobalHub
}

type ComponentStatus struct {
	Ready  bool
	Kind   string
	Reason string
	Msg    string
}
