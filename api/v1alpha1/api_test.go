package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestSchemeRegistersBothKinds(t *testing.T) {
	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"City", "CityList", "DoltCluster", "DoltClusterList"} {
		if !s.Recognizes(GroupVersion.WithKind(kind)) {
			t.Errorf("kind %s is not registered in %s", kind, GroupVersion)
		}
	}
}

func TestGroupVersion(t *testing.T) {
	if GroupVersion.String() != "gascity.com/v1alpha1" {
		t.Fatalf("unexpected group version %s", GroupVersion)
	}
}

func TestDefaultsAreStable(t *testing.T) {
	if DefaultDoltVersion != "2.6.0" || DefaultDoltMaxConnections != 500 {
		t.Fatalf("Dolt defaults changed: %s %d", DefaultDoltVersion, DefaultDoltMaxConnections)
	}
	if DefaultGitRef != "main" || DefaultGracePeriod != 60 || MaxCityNameLength != 52 {
		t.Fatal("city defaults changed")
	}
}
