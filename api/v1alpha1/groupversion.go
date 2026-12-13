package v1alpha1

import "k8s.io/apimachinery/pkg/runtime/schema"

const (
	GroupName          = "model.modelsphere.dev"
	Version            = "v1alpha1"
	DefaultLabelPrefix = GroupName
)

var (
	SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: Version}

	NodeModelGVR = schema.GroupVersionResource{
		Group:    GroupName,
		Version:  Version,
		Resource: "nodemodels",
	}
	NodeModelGVK = schema.GroupVersionKind{
		Group:   GroupName,
		Version: Version,
		Kind:    "NodeModel",
	}

	ModelSourceGVR = schema.GroupVersionResource{
		Group:    GroupName,
		Version:  Version,
		Resource: "modelsources",
	}
	ModelSourceGVK = schema.GroupVersionKind{
		Group:   GroupName,
		Version: Version,
		Kind:    "ModelSource",
	}
	ModelTaskGVR = schema.GroupVersionResource{Group: GroupName, Version: Version, Resource: "modeltasks"}
	ModelTaskGVK = schema.GroupVersionKind{Group: GroupName, Version: Version, Kind: "ModelTask"}
)
