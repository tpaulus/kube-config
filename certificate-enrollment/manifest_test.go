package main

import (
	"encoding/json"
	"io"
	"os"
	"testing"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestDeploymentManifests(t *testing.T) {
	for _, file := range []string{"k8s/enrollment.yaml", "../argocd/applications/certificate-enrollment.yaml"} {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		decoder := yaml.NewYAMLOrJSONDecoder(f, 4096)
		for {
			var object map[string]any
			if err := decoder.Decode(&object); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			data, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			var target any
			switch object["kind"] {
			case "ServiceAccount":
				target = &corev1.ServiceAccount{}
			case "Role":
				target = &rbacv1.Role{}
			case "RoleBinding":
				target = &rbacv1.RoleBinding{}
			case "Deployment":
				target = &appsv1.Deployment{}
			case "Service":
				target = &corev1.Service{}
			case "NetworkPolicy":
				target = &networkingv1.NetworkPolicy{}
			case "Ingress":
				target = &networkingv1.Ingress{}
			case "Certificate":
				target = &cmapi.Certificate{}
			case "Middleware", "Application":
				continue
			default:
				t.Fatalf("%s: unexpected kind %v", file, object["kind"])
			}
			if err := json.Unmarshal(data, target); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			if ingress, ok := target.(*networkingv1.Ingress); ok {
				if ingress.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] != "websecure" ||
					ingress.Annotations["external-dns.kubernetes.io/ingress-hostname-source"] != "annotation-only" {
					t.Fatal("enrollment ingress is not restricted to the internal listener and DNS")
				}
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
