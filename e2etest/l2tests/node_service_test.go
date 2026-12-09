// SPDX-License-Identifier:Apache-2.0

package l2tests

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type handoverExecutor struct {
	wgetAttempts int
}

func (e *handoverExecutor) Exec(cmd string, args ...string) (string, error) {
	switch cmd {
	case "ip":
		if len(args) > 0 && args[0] == "--json" {
			return `[{"ifname":"eth0","addr_info":[{"local":"192.0.2.1","prefixlen":24}]}]`, nil
		}
		if len(args) == 3 && args[0] == "neigh" && args[1] == "show" {
			return "192.0.2.10 dev eth0 lladdr 02:00:00:00:00:02 REACHABLE", nil
		}
		if len(args) == 2 && args[0] == "neigh" && args[1] == "show" {
			return "192.0.2.2 dev eth0 lladdr 02:00:00:00:00:02 REACHABLE", nil
		}
	case "arping", "ping":
		return "", nil
	case "wget":
		e.wgetAttempts++
		if e.wgetAttempts <= 2 {
			return "", errors.New("HTTP request failed")
		}
		return "", nil
	}
	return "", fmt.Errorf("unexpected command %s %v", cmd, args)
}

func TestNodeForServiceRetriesHTTPFailures(t *testing.T) {
	svc := &corev1.Service{
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
			Ingress: []corev1.LoadBalancerIngress{{IP: "192.0.2.10"}},
		}},
	}
	nodes := []corev1.Node{{
		ObjectMeta: metav1.ObjectMeta{Name: "new-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "192.0.2.2"},
		}},
	}}
	exc := &handoverExecutor{}

	node, err := nodeForService(svc, nodes, exc)
	if err == nil || node != nil {
		t.Fatalf("failed HTTP lookup returned node %v and error %v", node, err)
	}

	g := gomega.NewWithT(t)
	g.Eventually(func() (*corev1.Node, error) {
		return nodeForService(svc, nodes, exc)
	}, time.Second, time.Millisecond).Should(gomega.And(
		gomega.Not(gomega.BeNil()),
		gomega.HaveField("Name", gomega.Not(gomega.Equal("old-node"))),
	))
	if exc.wgetAttempts != 3 {
		t.Fatalf("failover accepted after %d HTTP attempts; want 3", exc.wgetAttempts)
	}
}
