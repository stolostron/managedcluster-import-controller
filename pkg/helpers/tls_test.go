// Copyright (c) Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package helpers

import (
	"crypto/tls"
	"slices"
	"testing"

	ocinfrav1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetTLSConfigForServer_Modern(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileModernType,
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)
	if tlsConfig.MinVersion != tls.VersionTLS13 {
		t.Errorf("Expected TLS 1.3 for Modern profile, got %v", tlsConfig.MinVersion)
	}
	// TLS 1.3 should not set CipherSuites
	if len(tlsConfig.CipherSuites) != 0 {
		t.Errorf("Expected no cipher suites for TLS 1.3, got %v", tlsConfig.CipherSuites)
	}
}

func TestGetTLSConfigForServer_Intermediate(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileIntermediateType,
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2 for Intermediate profile, got %v", tlsConfig.MinVersion)
	}
	// Should have cipher suites for TLS 1.2
	if len(tlsConfig.CipherSuites) == 0 {
		t.Errorf("Expected cipher suites for TLS 1.2 Intermediate profile, got none")
	}
}

func TestGetTLSConfigForServer_NotOCP(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = false

	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	tlsConfig := GetTLSConfigForServer(client)
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2 fallback for non-OCP, got %v", tlsConfig.MinVersion)
	}
}

func TestGetTLSConfigForServer_Old(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileOldType,
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)
	// Old profile allows TLS 1.0 per cluster admin configuration
	if tlsConfig.MinVersion != tls.VersionTLS10 {
		t.Errorf("Expected TLS 1.0 for Old profile, got %v", tlsConfig.MinVersion)
	}
	if len(tlsConfig.CipherSuites) == 0 {
		t.Errorf("Expected cipher suites for Old profile, got none")
	}
}

func TestGetTLSConfigForServer_Custom(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileCustomType,
				Custom: &ocinfrav1.CustomTLSProfile{
					TLSProfileSpec: ocinfrav1.TLSProfileSpec{
						MinTLSVersion: ocinfrav1.VersionTLS12,
						Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2 for Custom profile, got %v", tlsConfig.MinVersion)
	}
	if len(tlsConfig.CipherSuites) != 1 {
		t.Errorf("Expected 1 cipher suite for Custom profile, got %d", len(tlsConfig.CipherSuites))
	}
}

func TestGetTLSConfigForServer_NilProfile(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	// APIServer with no TLS profile set - should default to Intermediate
	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2 (Intermediate default) for nil profile, got %v", tlsConfig.MinVersion)
	}
	// An unset profile means Intermediate on OpenShift, so the nil case must
	// match the explicit Intermediate profile: its cipher suites and groups,
	// not just the TLS version floor.
	if len(tlsConfig.CipherSuites) == 0 {
		t.Errorf("Expected Intermediate cipher suites for nil profile, got none")
	}
	expectedCurves := []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}
	if !slices.Equal(tlsConfig.CurvePreferences, expectedCurves) {
		t.Errorf("Expected CurvePreferences %v for nil profile (Intermediate default), got %v",
			expectedCurves, tlsConfig.CurvePreferences)
	}
}

func TestGetTLSConfigForServer_MissingAPIServer(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	// No APIServer object created
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	tlsConfig := GetTLSConfigForServer(client)
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2 fallback when APIServer missing, got %v", tlsConfig.MinVersion)
	}
}

func TestGetTLSConfigForServer_CustomGroups(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileCustomType,
				Custom: &ocinfrav1.CustomTLSProfile{
					TLSProfileSpec: ocinfrav1.TLSProfileSpec{
						MinTLSVersion: ocinfrav1.VersionTLS12,
						Groups: []ocinfrav1.TLSGroup{
							ocinfrav1.TLSGroupX25519MLKEM768,
							ocinfrav1.TLSGroupSecP256r1,
						},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)

	expected := []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256}
	if !slices.Equal(tlsConfig.CurvePreferences, expected) {
		t.Errorf("Expected CurvePreferences %v for custom profile groups, got %v",
			expected, tlsConfig.CurvePreferences)
	}
}

func TestGetTLSConfigForServer_PredefinedProfileGroups(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileIntermediateType,
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)

	// The predefined profiles carry groups in the vendored openshift/api
	// (X25519MLKEM768, X25519, secp256r1, secp384r1); they must flow through
	// to the serving config without any explicit configuration.
	expected := []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}
	if !slices.Equal(tlsConfig.CurvePreferences, expected) {
		t.Errorf("Expected CurvePreferences %v for Intermediate profile, got %v",
			expected, tlsConfig.CurvePreferences)
	}
}

func TestGetTLSConfigForServer_NoGroups(t *testing.T) {
	originalDeployOnOCP := DeployOnOCP
	defer func() { DeployOnOCP = originalDeployOnOCP }()

	DeployOnOCP = true

	// A custom profile without groups leaves CurvePreferences nil, so Go's
	// default group preferences apply.
	apiServer := &ocinfrav1.APIServer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: ocinfrav1.APIServerSpec{
			TLSSecurityProfile: &ocinfrav1.TLSSecurityProfile{
				Type: ocinfrav1.TLSProfileCustomType,
				Custom: &ocinfrav1.CustomTLSProfile{
					TLSProfileSpec: ocinfrav1.TLSProfileSpec{
						MinTLSVersion: ocinfrav1.VersionTLS12,
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = ocinfrav1.Install(scheme)

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(apiServer).
		Build()

	tlsConfig := GetTLSConfigForServer(client)

	if len(tlsConfig.CurvePreferences) != 0 {
		t.Errorf("Expected no CurvePreferences for a profile without groups, got %v",
			tlsConfig.CurvePreferences)
	}
}
