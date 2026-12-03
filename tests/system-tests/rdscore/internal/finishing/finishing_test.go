//go:build unit_test

package finishing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"net/netip"
	"testing"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestApproveWorkerCSRs(t *testing.T) {
	const worker = "worker.example.test"

	clientCSR := newTestCSR(t, "client", worker, "")
	servingCSR := newTestCSR(t, "serving", worker, "192.0.2.5")
	unrelated := newTestCSR(t, "unrelated", "another.example.test", "")
	wrongIP := newTestCSR(t, "wrong-ip", worker, "192.0.2.6")
	wrongRequester := servingCSR.DeepCopy()
	wrongRequester.Name = "wrong-requester"
	wrongRequester.Spec.Username = "system:node:another.example.test"
	wrongSigner := clientCSR.DeepCopy()
	wrongSigner.Name = "wrong-signer"
	wrongSigner.Spec.SignerName = certificatesv1.KubeAPIServerClientSignerName
	wrongUsage := clientCSR.DeepCopy()
	wrongUsage.Name = "wrong-usage"
	wrongUsage.Spec.Usages = append(wrongUsage.Spec.Usages, certificatesv1.UsageCertSign)
	malformed := clientCSR.DeepCopy()
	malformed.Name = "malformed"
	malformed.Spec.Request = []byte("invalid PEM")
	denied := clientCSR.DeepCopy()
	denied.Name = "denied"
	denied.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{
		{Type: certificatesv1.CertificateDenied, Status: "True"},
	}

	kube := fake.NewClientset(clientCSR, servingCSR, unrelated, wrongIP, wrongRequester, wrongSigner, wrongUsage,
		malformed, denied)
	apiClient := &clients.Settings{K8sClient: kube}
	if _, err := approveWorkerCSRs(context.Background(), apiClient, worker, []netip.Addr{netip.MustParseAddr("192.0.2.5")}); err != nil {
		t.Fatal(err)
	}

	approved := map[string]bool{}
	for _, action := range kube.Actions() {
		if action.GetVerb() == "list" {
			continue
		}

		if action.GetVerb() != "update" || action.GetSubresource() != "approval" {
			t.Fatalf("unexpected write: %s %s", action.GetVerb(), action.GetSubresource())
		}

		update, ok := action.(ktesting.UpdateAction)
		if !ok {
			t.Fatalf("expected approval update, got %T", action)
		}
		csr, ok := update.GetObject().(*certificatesv1.CertificateSigningRequest)
		if !ok || len(csr.Status.Conditions) != 1 || csr.Status.Conditions[0].Type != certificatesv1.CertificateApproved {
			t.Fatalf("expected an Approved condition, got %+v", update.GetObject())
		}
		approved[csr.Name] = true
	}

	if len(approved) != 2 || !approved[clientCSR.Name] || !approved[servingCSR.Name] {
		t.Errorf("approved %v; want only %s and %s", approved, clientCSR.Name, servingCSR.Name)
	}
}

func newTestCSR(t *testing.T, name, worker, servingIP string) *certificatesv1.CertificateSigningRequest {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	identity := "system:node:" + worker
	request := x509.CertificateRequest{Subject: pkix.Name{CommonName: identity, Organization: []string{"system:nodes"}}}
	spec := certificatesv1.CertificateSigningRequestSpec{
		SignerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
		Username:   nodeBootstrapper,
		Groups:     []string{"system:serviceaccounts:openshift-machine-config-operator"},
		Usages:     []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
	}

	if servingIP != "" {
		request.DNSNames = []string{worker}
		request.IPAddresses = []net.IP{net.ParseIP(servingIP)}
		spec.SignerName = certificatesv1.KubeletServingSignerName
		spec.Username = identity
		spec.Groups = []string{"system:nodes"}
		spec.Usages[1] = certificatesv1.UsageServerAuth
	}

	der, err := x509.CreateCertificateRequest(rand.Reader, &request, key)
	if err != nil {
		t.Fatal(err)
	}

	spec.Request = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})

	return &certificatesv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}
