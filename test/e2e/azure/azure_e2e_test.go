/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package azure_e2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
	azureplatform "github.com/openshift/bgp-cloud-connector/internal/platform/azure"
	e2e "github.com/openshift/bgp-cloud-connector/test/e2e"
)

const (
	frrNamespace           = "openshift-frr-k8s"
	operatorNamespace      = "openshift-bgp-cloud-connector"
	frrConfigNamePrefix    = "bgp-cc-"
	routeAdvertisementName = "bgp-cc-route-advertisements"

	pollInterval = 10 * time.Second

	// The operator writes status once, at the end of a reconcile, so
	// nothing it reports arrives before the cloud work has also
	// finished. Measured on 10 September against three router nodes:
	// discovery a second after the apply, three peerings at 3m40s,
	// 2m21s and 2m24s, and the configuration Ready 8m50s in.
	reconcileTimeout = 20 * time.Minute

	// One write at a time on a Route Server, so a peering the operator
	// has to rebuild waits behind anything already in flight.
	peeringSettleTimeout = 15 * time.Minute

	// Removing the configuration makes the operator delete every
	// peering before it clears the finalizer, serially, minutes each.
	cleanupTimeout = 20 * time.Minute
)

var bgpSessionStateGVK = schema.GroupVersionKind{
	Group: "frrk8s.metallb.io", Version: "v1beta1", Kind: "BGPSessionState",
}

var _ = Describe("Azure E2E", Ordered, func() {
	var configCR *networkingapi.BGPCloudConfiguration
	var routingCR *networkingapi.BGPRouting

	// Setup lives here rather than in the first spec so that any spec
	// can be run on its own. Ginkgo runs BeforeAll whatever you focus,
	// so `--focus=AZURE-03` still gets a cluster with the CRs applied,
	// which is how you debug one assertion without waiting out the
	// others.
	BeforeAll(func(ctx context.Context) {
		// On ARO the operator receives lock permission inside E2E-AZURE-08.
		if !lockAsOperator {
			By("removing any leftover forwarding-failure NIC lock")
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			for i := range nodes {
				nic, nicErr := nicForNode(ctx, &nodes[i])
				Expect(nicErr).NotTo(HaveOccurred())
				Expect(nic).NotTo(BeNil())
				Expect(nic.ID).NotTo(BeNil())
				Expect(deleteForwardingFailureLock(ctx, *nic.ID)).To(Succeed())
			}
		}

		By("applying BGPCloudConfiguration CR")
		configCR = bgpConfig.DeepCopy()
		configCR.ResourceVersion = ""
		Expect(e2e.CreateOrReuse(ctx, k8sClient, configCR, e2e.ReuseCRs)).To(Succeed())

		By("waiting for config phase=Ready")
		Eventually(func(g Gomega) {
			cfg := &networkingapi.BGPCloudConfiguration{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			g.Expect(cfg.Status.Phase).To(Equal(networkingapi.PhaseReady))
		}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

		By("creating labeled namespace for ClusterUDN")
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: bgpRouting.Spec.Network.Name,
				Labels: map[string]string{
					"k8s.ovn.org/primary-user-defined-network": "",
					"cluster-udn": bgpRouting.Spec.Network.Name,
				},
			},
		}
		Expect(e2e.CreateOrReuse(ctx, k8sClient, ns, e2e.ReuseCRs)).To(Succeed())

		By("applying BGPRouting CR")
		routingCR = bgpRouting.DeepCopy()
		routingCR.ResourceVersion = ""
		Expect(e2e.CreateOrReuse(ctx, k8sClient, routingCR, e2e.ReuseCRs)).To(Succeed())

		By("waiting for routing phase=Ready")
		Eventually(func(g Gomega) {
			rt := &networkingapi.BGPRouting{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: routingCR.Name}, rt)).To(Succeed())
			g.Expect(rt.Status.Phase).To(Equal(networkingapi.PhaseReady))
		}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-01: the operator discovered the estate and peered with it
	// ---------------------------------------------------------------
	Context("E2E-AZURE-01: Full stack reconcile", func() {
		It("should report one peer group, a peering per router node and forwarding enabled", func(ctx context.Context) {
			By("verifying the discovered peering plan is one group keyed on the Route Server")
			cfg := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			// Azure allows one Route Server per virtual network and
			// presents a redundant pair of addresses for the whole
			// vnet, so there is exactly one group here where AWS has
			// one per availability zone.
			Expect(cfg.Status.PeerGroups).To(HaveLen(1),
				"Azure discovery should report a single peer group")
			group := cfg.Status.PeerGroups[0]
			Expect(group.Key).To(Equal(bgpConfig.Spec.Azure.RouteServerName))
			Expect(group.Neighbors).To(HaveLen(2),
				"a Route Server presents two virtualRouterIps")
			for _, n := range group.Neighbors {
				Expect(n.Address).NotTo(BeEmpty())
				// A Route Server's ASN is fixed by Azure at 65515 and
				// the node addresses are not in its subnet, so every
				// neighbour is multi-hop external BGP.
				Expect(n.RemoteASN).To(BeNumerically("==", 65515))
				Expect(n.EBGPMultiHop).To(BeTrue())
			}

			By("verifying one FRRConfiguration exists")
			frrCfg := &unstructured.Unstructured{}
			frrCfg.SetGroupVersionKind(schema.GroupVersionKind{
				Group: "frrk8s.metallb.io", Version: "v1beta1", Kind: "FRRConfiguration",
			})
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      fmt.Sprintf("%s%d", frrConfigNamePrefix, 1),
				Namespace: frrNamespace,
			}, frrCfg)).To(Succeed())

			By("verifying Azure has one peering per router node, at the cluster's ASN")
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes).NotTo(BeEmpty(), "expected at least one router node")

			peerings, err := managedPeerings(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(peerings).To(HaveLen(len(nodes)),
				"one peering per router node: Azure peers the nodes, not the zones")

			byIP := make(map[string]observedPeering, len(peerings))
			for _, p := range peerings {
				byIP[p.PeerIP] = p
			}
			for _, n := range nodes {
				ip := nodeInternalIP(&n)
				Expect(ip).NotTo(BeEmpty(), "node %s has no internal address", n.Name)
				p, ok := byIP[ip]
				Expect(ok).To(BeTrue(), "no Route Server peering for node %s at %s", n.Name, ip)
				Expect(p.PeerASN).To(BeNumerically("==", bgpConfig.Spec.BGP.LocalASN))
				// A peering Azure failed to apply keeps its name, IP
				// and ASN, so the state is the only thing that says it
				// is really there.
				Expect(p.ProvisioningState).To(Equal("Succeeded"),
					"peering %s for node %s is %s", p.Name, n.Name, p.ProvisioningState)
			}

			By("verifying IP forwarding is enabled on every router node's interface")
			for _, n := range nodes {
				nic, nicErr := nicForNode(ctx, &n)
				Expect(nicErr).NotTo(HaveOccurred())
				Expect(nic).NotTo(BeNil(), "no interface found for node %s", n.Name)
				Expect(nic.Properties.EnableIPForwarding).NotTo(BeNil())
				Expect(*nic.Properties.EnableIPForwarding).To(BeTrue(),
					"node %s would drop forwarded packets, and every condition would still be True", n.Name)
			}

			By("verifying ClusterUDN and RouteAdvertisements exist")
			cudn := &unstructured.Unstructured{}
			cudn.SetGroupVersionKind(schema.GroupVersionKind{
				Group: "k8s.ovn.org", Version: "v1", Kind: "ClusterUserDefinedNetwork",
			})
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "cluster-udn-" + bgpRouting.Spec.Network.Name,
			}, cudn)).To(Succeed())

			ra := &unstructured.Unstructured{}
			ra.SetGroupVersionKind(schema.GroupVersionKind{
				Group: "k8s.ovn.org", Version: "v1", Kind: "RouteAdvertisements",
			})
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: routeAdvertisementName}, ra)).To(Succeed())

			By("verifying every router node has an Established BGP session")
			assertBGPEstablished(ctx)
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-02: a peering removed behind the operator's back
	// ---------------------------------------------------------------
	Context("E2E-AZURE-02: Route Server peering deleted", func() {
		It("should rebuild the peering and re-establish the session", func(ctx context.Context) {
			peerings, err := managedPeerings(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(peerings).NotTo(BeEmpty())
			victim := peerings[0]

			By("deleting peering " + victim.Name + " via the Azure API")
			Expect(deletePeering(ctx, victim.Name)).To(Succeed())

			Eventually(func(g Gomega) {
				current, listErr := managedPeerings(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				for _, p := range current {
					g.Expect(p.Name).NotTo(Equal(victim.Name))
				}
			}).WithTimeout(2*time.Minute).WithPolling(pollInterval).Should(Succeed(),
				"the peering should be gone before we watch it come back")

			By("waiting for the operator to rebuild it")
			Eventually(func(g Gomega) {
				current, listErr := managedPeerings(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				found := false
				for _, p := range current {
					if p.Name == victim.Name {
						found = true
						g.Expect(p.PeerIP).To(Equal(victim.PeerIP))
						g.Expect(p.ProvisioningState).To(Equal("Succeeded"))
					}
				}
				g.Expect(found).To(BeTrue(), "peering %s was not rebuilt", victim.Name)
			}).WithTimeout(peeringSettleTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting for the session to re-establish")
			assertBGPEstablished(ctx)
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-03: forwarding turned off behind the operator's back
	// ---------------------------------------------------------------
	Context("E2E-AZURE-03: IP forwarding disabled on a router node", func() {
		It("should enable it again", func(ctx context.Context) {
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes).NotTo(BeEmpty())
			victim := nodes[0]

			nic, err := nicForNode(ctx, &victim)
			Expect(err).NotTo(HaveOccurred())
			Expect(nic).NotTo(BeNil())

			By("disabling enableIPForwarding on " + victim.Name)
			Expect(disableForwarding(ctx, nic)).To(Succeed())

			By("waiting for the operator to put it back")
			// This is the failure that looks healthy: with forwarding
			// off BGP still establishes and every condition stays True
			// while no packet reaches a pod.
			Eventually(func(g Gomega) {
				current, nicErr := nicForNode(ctx, &victim)
				g.Expect(nicErr).NotTo(HaveOccurred())
				g.Expect(current).NotTo(BeNil())
				g.Expect(current.Properties.EnableIPForwarding).NotTo(BeNil())
				g.Expect(*current.Properties.EnableIPForwarding).To(BeTrue())
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-04: a node stops being a router, then becomes one again
	// ---------------------------------------------------------------
	Context("E2E-AZURE-04: Router node leaves and rejoins the selector", func() {
		It("should drop a departing router node's peering and rebuild it when the node returns", func(ctx context.Context) {
			routerLeavesAndRejoins(ctx)
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-09: the same, with an frr-k8s pod stuck Pending
	//
	// frr-k8s runs on every node, so a node that cannot start its pod
	// leaves one Pending. That must not stop the operator acting on the
	// router nodes whose frr-k8s is running.
	// ---------------------------------------------------------------
	Context("E2E-AZURE-09: Router node leaves and rejoins while an frr-k8s pod is stuck Pending", func() {
		It("should still drop and rebuild the router node's peering", func(ctx context.Context) {
			By("creating an frr-k8s pod that can never be scheduled")
			// Left behind, it would hold every later spec to the same
			// condition, and every later run too. Registered before the
			// create, which can fail after the API has stored the pod;
			// deleting a pod that is not there is a no-op.
			DeferCleanup(func(ctx context.Context) {
				Expect(e2e.DeleteStuckFRRPod(ctx, k8sClient)).To(Succeed())
			})
			Expect(e2e.CreateStuckFRRPod(ctx, k8sClient)).To(Succeed())

			By("waiting for the scheduler to report it Unschedulable")
			Eventually(func() error {
				return e2e.CheckStuckFRRPodUnschedulable(ctx, k8sClient)
			}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			routerLeavesAndRejoins(ctx)

			// Had it gone part way through, the operator would have acted
			// with nothing stuck and this spec would pass for that reason.
			By("verifying the pod is still there and still Unschedulable")
			Expect(e2e.CheckStuckFRRPodUnschedulable(ctx, k8sClient)).To(Succeed())

			By("verifying the config still reports FRR ready")
			cfg := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(cfg.Status.Conditions, networkingapi.ConditionFRRNamespaceReady)).To(BeTrue(),
				"FRRNamespaceReady is not True with one frr-k8s pod Pending")
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-06: traffic from outside the cluster
	//
	// Before E2E-AZURE-05, which removes everything this needs. The
	// container is Ordered, so position is what decides.
	// ---------------------------------------------------------------
	Context("E2E-AZURE-06: Traffic from outside the cluster", func() {
		It("should reach a pod on every worker whose interface forwards, "+
			"from the client VM's own address, and no other", func(ctx context.Context) {
			namespace := bgpRouting.Spec.Network.Name

			By("reading the client VM's address")
			vmAddress, err := clientVMAddress(ctx)
			Expect(err).NotTo(HaveOccurred())

			By("running a netexec pod on every worker")
			Expect(e2e.EnsureNetexec(ctx, k8sClient, namespace)).To(Succeed())

			// Each node's expected result comes from its interface as
			// Azure reports it, not from its labels. A pod's reply leaves
			// through its own node's interface with the advertised
			// network's address as its source, and Azure drops that unless
			// forwarding is enabled on that interface. A node that left
			// the router set keeps whatever forwarding it was given, so
			// labels alone cannot say which nodes answer.
			// openshift/bgp-cloud-connector#121 describes the case where
			// the answer is no.
			var dests []e2e.Destination
			Eventually(func(g Gomega) {
				found, findErr := destinations(ctx, namespace)
				g.Expect(findErr).NotTo(HaveOccurred())
				dests = found
			}).WithTimeout(5 * time.Minute).WithPolling(pollInterval).Should(Succeed())

			routers, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			isRouter := map[string]bool{}
			for _, n := range routers {
				isRouter[n.Name] = true
			}
			addresses := make([]string, 0, len(dests))
			workers := make([]string, 0, len(dests))
			for _, d := range dests {
				GinkgoWriter.Printf("worker %s: pod %s, router=%v, forwarding=%v\n",
					d.Node, d.PodAddress, isRouter[d.Node], d.Forwarding)
				addresses = append(addresses, d.PodAddress)
				workers = append(workers, d.Node)
			}

			By(fmt.Sprintf("requesting /clientip from every pod via the client VM at %s", vmAddress))
			e2e.ProbeAllowingOVNKubeRestart(ctx, k8sClient, workers, 5*time.Minute, 30*time.Second, func(g Gomega) {
				answers, probeErr := probe(ctx, addresses)
				g.Expect(probeErr).NotTo(HaveOccurred())
				g.Expect(e2e.CheckAnswers(dests, answers, vmAddress)).To(Succeed())
			})

			// After the probe, so that a run which trips this has already
			// shown whether every pod it could reach answered.
			Expect(e2e.CheckCoverage(dests)).To(Succeed())
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-07: forwardingNodeSelector
	//
	// After E2E-AZURE-06 and before E2E-AZURE-05. 05 removes the CRs
	// this spec needs, and 06 has already waited for the advertised route,
	// so the probe here only waits for the replies. The spec turns
	// enableIPForwarding on for every worker and, as the operator never
	// turns it off, turns it off again when it ends on the workers that
	// started without it. The container is Ordered, so position decides.
	// ---------------------------------------------------------------
	Context("E2E-AZURE-07: forwardingNodeSelector", func() {
		It("should answer from every worker once the selector matches them, without adding peers", func(ctx context.Context) {
			namespace := bgpRouting.Spec.Network.Name

			By("reading the client VM's address")
			vmAddress, err := clientVMAddress(ctx)
			Expect(err).NotTo(HaveOccurred())

			By("making sure a netexec pod is running on every worker")
			Expect(e2e.EnsureNetexec(ctx, k8sClient, namespace)).To(Succeed())

			By("checking that at least one worker interface does not forward yet")
			var initial []e2e.Destination
			Eventually(func(g Gomega) {
				found, findErr := destinations(ctx, namespace)
				g.Expect(findErr).NotTo(HaveOccurred())
				initial = found
			}).WithTimeout(5 * time.Minute).WithPolling(pollInterval).Should(Succeed())
			Expect(slices.ContainsFunc(initial, func(d e2e.Destination) bool { return !d.Forwarding })).To(BeTrue(),
				"every worker interface already forwards, so the selector cannot be seen turning forwarding on; "+
					"run this spec on a cluster where a worker still has IP forwarding off")

			var restore []string
			for _, d := range initial {
				if !d.Forwarding {
					restore = append(restore, d.Node)
				}
			}
			DeferCleanup(func(ctx context.Context) {
				By("unsetting forwardingNodeSelector and waiting for the cloud pass that saw it")
				gen, clearErr := e2e.ClearForwardingSelector(ctx, k8sClient, configCR.Name)
				Expect(clearErr).NotTo(HaveOccurred())
				Eventually(func() error {
					return e2e.CloudPassDone(ctx, k8sClient, configCR.Name, gen)
				}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

				By("turning IP forwarding back off for the workers that started without it")
				for _, name := range restore {
					node := &corev1.Node{}
					Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, node)).To(Succeed())
					nic, nicErr := nicForNode(ctx, node)
					Expect(nicErr).NotTo(HaveOccurred())
					Expect(nic).NotTo(BeNil())
					Expect(disableForwarding(ctx, nic)).To(Succeed())
				}
			})

			before, err := managedPeerings(ctx)
			Expect(err).NotTo(HaveOccurred())
			beforeIPs := peeringIPs(before)

			By("labelling the workers to select")
			selector, err := e2e.LabelForwardingWorkers(ctx, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func(ctx context.Context) {
				Expect(e2e.RemoveForwardingLabel(ctx, k8sClient)).To(Succeed())
			})

			By("setting forwardingNodeSelector to the labelled workers")
			cfg := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			patch := client.MergeFrom(cfg.DeepCopy())
			cfg.Spec.ForwardingNodeSelector = selector
			Expect(k8sClient.Patch(ctx, cfg, patch)).To(Succeed())
			patched := cfg.Generation

			By("waiting for the cloud pass that saw the selector to finish")
			Eventually(func(g Gomega) {
				fresh := &networkingapi.BGPCloudConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh)).To(Succeed())
				g.Expect(fresh.Status.Phase).To(Equal(networkingapi.PhaseReady))
				cond := meta.FindStatusCondition(fresh.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(cond.ObservedGeneration).To(Equal(patched))
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting until every worker interface forwards")
			var dests []e2e.Destination
			Eventually(func(g Gomega) {
				found, findErr := destinations(ctx, namespace)
				g.Expect(findErr).NotTo(HaveOccurred())
				g.Expect(found).NotTo(BeEmpty())
				for _, d := range found {
					g.Expect(d.Forwarding).To(BeTrue(), "enableIPForwarding still off on %s", d.Node)
				}
				dests = found
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			// At least one worker must not already be a speaker, or this selector adds nobody.
			routers, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(routers).NotTo(BeEmpty())
			Expect(len(dests)).To(BeNumerically(">", len(routers)))

			// Workers matched only by forwardingNodeSelector must not be added as peers.
			after, err := managedPeerings(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(peeringIPs(after)).To(ConsistOf(beforeIPs))

			addresses := make([]string, 0, len(dests))
			workers := make([]string, 0, len(dests))
			for _, d := range dests {
				addresses = append(addresses, d.PodAddress)
				workers = append(workers, d.Node)
			}

			// The advertised prefix is already programmed. The remaining wait is the reply from the other workers.
			By(fmt.Sprintf("requesting /clientip from every pod via the client VM at %s", vmAddress))
			e2e.ProbeAllowingOVNKubeRestart(ctx, k8sClient, workers, 2*time.Minute, 30*time.Second, func(g Gomega) {
				answers, probeErr := probe(ctx, addresses)
				g.Expect(probeErr).NotTo(HaveOccurred())
				g.Expect(e2e.CheckAnswers(dests, answers, vmAddress)).To(Succeed())
			})
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-08: one node cannot enable IP forwarding
	//
	// Late in the ordered suite because it deliberately disrupts one
	// established peer. E2E-AZURE-05 is the only spec after it and removes
	// the configuration and all managed peers.
	// ---------------------------------------------------------------
	Context("E2E-AZURE-08: Isolate IP forwarding failure", func() {
		It("should skip only the failed node and recover after the lock is removed", func(ctx context.Context) {
			By("choosing one established router node as the forwarding failure")
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(nodes)).To(BeNumerically(">=", 2), "the isolation check needs one failed and one healthy router node")
			victim, control := nodes[0], nodes[1]
			victimIP, controlIP := nodeInternalIP(&victim), nodeInternalIP(&control)
			Expect(victimIP).NotTo(BeEmpty())
			Expect(controlIP).NotTo(BeEmpty())
			victimNIC, err := nicForNode(ctx, &victim)
			Expect(err).NotTo(HaveOccurred())
			Expect(victimNIC).NotTo(BeNil())
			Expect(victimNIC.ID).NotTo(BeNil())
			Expect(victimNIC.Name).NotTo(BeNil())
			controlNIC, err := nicForNode(ctx, &control)
			Expect(err).NotTo(HaveOccurred())
			Expect(controlNIC).NotTo(BeNil())
			Expect(controlNIC.ID).NotTo(BeNil())
			Expect(controlNIC.Name).NotTo(BeNil())
			GinkgoWriter.Printf("failure target node=%s nic=%s; healthy control=%s\n",
				victim.Name, *victimNIC.Name, control.Name)

			cfg := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			Expect(cfg.Spec.ForwardingNodeSelector).To(BeEmpty(), "forwarding selector cleanup did not complete")
			selectorChanged := false
			lockAttached := false
			roleAssignment := ""
			forwarding := func(g Gomega, node *corev1.Node) bool {
				nic, nicErr := nicForNode(ctx, node)
				g.Expect(nicErr).NotTo(HaveOccurred())
				g.Expect(nic).NotTo(BeNil())
				g.Expect(nic.Properties.EnableIPForwarding).NotTo(BeNil())
				return *nic.Properties.EnableIPForwarding
			}

			// Register cleanup before the first mutation so every later failure attempts it.
			DeferCleanup(func(ctx context.Context) {
				var cleanupErrs []error
				if lockAttached {
					By("removing the temporary NIC lock")
					if err := deleteForwardingFailureLock(ctx, *victimNIC.ID); err != nil {
						cleanupErrs = append(cleanupErrs, fmt.Errorf("removing temporary NIC lock: %w", err))
					}
				}
				if roleAssignment != "" {
					By("removing the operator Locks Contributor assignment")
					if err := deleteOperatorLockRole(ctx, roleAssignment); err != nil {
						cleanupErrs = append(cleanupErrs, fmt.Errorf("removing operator role assignment: %w", err))
					}
				}
				if selectorChanged {
					if _, err := e2e.ClearForwardingSelector(ctx, k8sClient, configCR.Name); err != nil {
						cleanupErrs = append(cleanupErrs, fmt.Errorf("clearing forwarding selector: %w", err))
					}
				}
				Expect(errors.Join(cleanupErrs...)).NotTo(HaveOccurred())
			})
			if lockAsOperator {
				By("granting the operator SP temporary Locks Contributor access")
				roleAssignment, err = grantOperatorLockRole(ctx)
				Expect(err).NotTo(HaveOccurred())
			}

			before, err := managedPeerings(ctx)
			Expect(err).NotTo(HaveOccurred())
			oldPeers := map[string]string{}
			for _, peer := range before {
				if peer.ProvisioningState == "Succeeded" && (peer.PeerIP == victimIP || peer.PeerIP == controlIP) {
					oldPeers[peer.PeerIP] = peer.Name
				}
			}
			Expect(oldPeers[victimIP]).NotTo(BeEmpty(), "victim %s has no succeeded peering to remove", victim.Name)
			Expect(oldPeers[controlIP]).NotTo(BeEmpty(), "control %s has no succeeded peering to preserve", control.Name)

			By("turning IP forwarding off and locking only the victim NIC against writes")
			Eventually(func(g Gomega) {
				if lockAttached {
					g.Expect(deleteForwardingFailureLock(ctx, *victimNIC.ID)).To(Succeed())
					lockAttached = false
				}
				g.Expect(disableForwarding(ctx, victimNIC)).To(Succeed())
				lockAttached = true
				g.Expect(createForwardingFailureLock(ctx, *victimNIC.ID)).To(Succeed(),
					"the Azure E2E identity needs Microsoft.Authorization/locks/write")
				g.Expect(forwarding(g, &victim)).To(BeFalse(), "the operator repaired the victim before the lock was attached")
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("turning IP forwarding off for one healthy control")
			Expect(disableForwarding(ctx, controlNIC)).To(Succeed())

			By("changing generation without changing the effective router set")
			patch := client.MergeFrom(cfg.DeepCopy())
			cfg.Spec.ForwardingNodeSelector = cfg.Spec.RouterNodeSelector
			selectorChanged = true
			Expect(k8sClient.Patch(ctx, cfg, patch)).To(Succeed())
			failureGeneration := cfg.Generation

			By("waiting for the partial cloud pass to report the victim")
			Eventually(func(g Gomega) {
				fresh := &networkingapi.BGPCloudConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh)).To(Succeed())
				g.Expect(fresh.Status.Phase).To(Equal(networkingapi.PhaseDegraded))
				cond := meta.FindStatusCondition(fresh.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("CloudReconcileFailed"))
				g.Expect(cond.ObservedGeneration).To(Equal(failureGeneration))
				g.Expect(cond.Message).To(ContainSubstring(victim.Name))
				g.Expect(cond.Message).To(ContainSubstring(*victimNIC.Name))
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("verifying the victim remains disabled while the healthy control is repaired")
			Eventually(func(g Gomega) {
				g.Expect(forwarding(g, &victim)).To(BeFalse())
				g.Expect(forwarding(g, &control)).To(BeTrue(), "healthy control %s was not reconciled", control.Name)
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting for the unsafe victim peering to be removed")
			Eventually(func(g Gomega) {
				peers, listErr := managedPeerings(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				controlPresent := false
				for _, peer := range peers {
					g.Expect(peer.PeerIP).NotTo(Equal(victimIP), "victim peering %s remains", peer.Name)
					if peer.PeerIP == controlIP {
						controlPresent = true
						g.Expect(peer.Name).To(Equal(oldPeers[controlIP]))
						g.Expect(peer.ProvisioningState).To(Equal("Succeeded"))
					}
				}
				g.Expect(controlPresent).To(BeTrue(), "healthy control peering %s was removed", oldPeers[controlIP])
			}).WithTimeout(peeringSettleTimeout).WithPolling(pollInterval).Should(Succeed())

			By("removing the lock and relying on the degraded retry to recover")
			Expect(deleteForwardingFailureLock(ctx, *victimNIC.ID)).To(Succeed())
			lockAttached = false

			By("waiting for forwarding, the peering, and Ready status")
			Eventually(func(g Gomega) {
				g.Expect(forwarding(g, &victim)).To(BeTrue())
				peers, listErr := managedPeerings(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				found := slices.ContainsFunc(peers, func(peer observedPeering) bool {
					return peer.PeerIP == victimIP && peer.Name == oldPeers[victimIP] && peer.ProvisioningState == "Succeeded"
				})
				g.Expect(found).To(BeTrue())
				fresh := &networkingapi.BGPCloudConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh)).To(Succeed())
				g.Expect(fresh.Status.Phase).To(Equal(networkingapi.PhaseReady))
			}).WithTimeout(peeringSettleTimeout).WithPolling(pollInterval).Should(Succeed())

			By("restoring the original forwarding selector")
			restoredGeneration, err := e2e.ClearForwardingSelector(ctx, k8sClient, configCR.Name)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() error {
				return e2e.CloudPassDone(ctx, k8sClient, configCR.Name, restoredGeneration)
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
			selectorChanged = false
		})
	})

	// ---------------------------------------------------------------
	// E2E-AZURE-05: deletion order and cleanup
	// ---------------------------------------------------------------
	Context("E2E-AZURE-05: Deletion cleanup", func() {
		It("should block config deletion while routing exists, then remove every peering", func(ctx context.Context) {
			By("reading the config and the CredentialsRequest it should own")
			current := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, current)).To(Succeed())

			credentialsRequest := &unstructured.Unstructured{}
			credentialsRequest.SetGroupVersionKind(azureplatform.CredentialsRequestGVK)
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      azureplatform.CredentialsRequestName,
				Namespace: azureplatform.CredentialsRequestNamespace,
			}, credentialsRequest)
			Expect(client.IgnoreNotFound(err)).To(Succeed())
			// An operator that found a credential of its own -- an az
			// login on the desk this is run from -- asks the cluster
			// for none, so on such a run there is nothing to own and
			// nothing to collect. Said out loud, because an assertion
			// that passes for want of an object reads exactly like one
			// that passed on its merits.
			askedForCredentials := err == nil
			if askedForCredentials {
				Expect(e2e.CheckOwnedByConfig(credentialsRequest, current)).To(Succeed())
			} else {
				GinkgoWriter.Println("no CredentialsRequest: this operator resolved a credential without asking the cluster")
			}

			By("attempting to delete the config CR while the routing CR still exists")
			Expect(k8sClient.Delete(ctx, configCR)).To(Succeed())

			By("verifying the config CR survives, held by its finalizer")
			Consistently(func(g Gomega) {
				cfg := &networkingapi.BGPCloudConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())

			By("deleting the routing CR")
			Expect(k8sClient.Delete(ctx, routingCR)).To(Succeed())
			Eventually(func(g Gomega) {
				rt := &networkingapi.BGPRouting{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: routingCR.Name}, rt)
				g.Expect(client.IgnoreNotFound(err)).To(Succeed())
				g.Expect(err).To(HaveOccurred(), "routing CR should be gone")
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting for the config CR to be removed")
			Eventually(func(g Gomega) {
				cfg := &networkingapi.BGPCloudConfiguration{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)
				g.Expect(client.IgnoreNotFound(err)).To(Succeed())
				g.Expect(err).To(HaveOccurred(), "config CR should be gone")
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			if askedForCredentials {
				By("verifying the CredentialsRequest went with the config")
				Eventually(func(g Gomega) {
					cr := &unstructured.Unstructured{}
					cr.SetGroupVersionKind(azureplatform.CredentialsRequestGVK)
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      azureplatform.CredentialsRequestName,
						Namespace: azureplatform.CredentialsRequestNamespace,
					}, cr)
					g.Expect(client.IgnoreNotFound(err)).To(Succeed())
					g.Expect(err).To(HaveOccurred(), "the CredentialsRequest should have been collected with the config")
				}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
			}

			By("verifying every peering this cluster owned has gone from the Route Server")
			Eventually(func(g Gomega) {
				current, listErr := managedPeerings(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				g.Expect(current).To(BeEmpty())
			}).WithTimeout(peeringSettleTimeout).WithPolling(pollInterval).Should(Succeed())

			By("deleting the test namespace")
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bgpRouting.Spec.Network.Name}}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
		})
	})
})

// routerLeavesAndRejoins takes the router labels off one router node, waits
// for its peering to go and the others to stay, puts the labels back, and
// waits for the peering to come back and every router node to be Established.
// The labels are restored at cleanup whatever happens, so a failure leaves the
// cluster as the later specs expect to find it.
func routerLeavesAndRejoins(ctx context.Context) {
	nodes, err := routerNodes(ctx)
	Expect(err).NotTo(HaveOccurred())
	// Below two, taking one away empties the selector, and the
	// operator reads an empty node list as a selector glitch
	// rather than a request to release the estate. The spec
	// would then pass with the operator having done nothing.
	Expect(len(nodes)).To(BeNumerically(">=", 2),
		"this spec needs at least two router nodes, so that removing one still leaves a router")

	victim := nodes[0]
	victimIP := nodeInternalIP(&victim)
	Expect(victimIP).NotTo(BeEmpty(), "node %s has no internal address", victim.Name)

	survivorIPs := make([]string, 0, len(nodes)-1)
	for i := range nodes[1:] {
		survivorIPs = append(survivorIPs, nodeInternalIP(&nodes[1:][i]))
	}

	By("removing the router labels from " + victim.Name)
	// Put back whatever happens below, so a failure here leaves
	// the cluster as the cleanup spec and the next run expect to
	// find it rather than one node short. Registered before the
	// unlabel, which can fail after the API has applied it;
	// relabelling a node that kept its labels is a no-op.
	DeferCleanup(func(ctx context.Context) {
		labelRouterNode(ctx, victim.Name)
	})
	unlabelRouterNode(ctx, victim.Name)
	// Nothing asks for a reconcile here. A label is a change
	// the controller watches, and the configuration requeues
	// every five minutes besides, so the operator reaches this
	// on its own. Which of the two got it there is not
	// something this spec can tell you.

	By("waiting for its peering to go, and for the others to stay")
	Eventually(func(g Gomega) {
		current, listErr := managedPeerings(ctx)
		g.Expect(listErr).NotTo(HaveOccurred())
		ips := peeringIPs(current)
		g.Expect(ips).NotTo(ContainElement(victimIP),
			"the Route Server still peers %s, which is no longer a router node", victim.Name)
		for _, ip := range survivorIPs {
			g.Expect(ips).To(ContainElement(ip),
				"unlabelling one node took the peering for %s with it", ip)
		}
	}).WithTimeout(peeringSettleTimeout).WithPolling(pollInterval).Should(Succeed())

	By("putting the router labels back on " + victim.Name)
	labelRouterNode(ctx, victim.Name)

	By("waiting for the peering to come back")
	Eventually(func(g Gomega) {
		current, listErr := managedPeerings(ctx)
		g.Expect(listErr).NotTo(HaveOccurred())
		found := false
		for _, p := range current {
			if p.PeerIP == victimIP {
				found = true
				g.Expect(p.ProvisioningState).To(Equal("Succeeded"),
					"peering %s for node %s is %s", p.Name, victim.Name, p.ProvisioningState)
			}
		}
		g.Expect(found).To(BeTrue(),
			"no peering came back for node %s at %s", victim.Name, victimIP)
	}).WithTimeout(peeringSettleTimeout).WithPolling(pollInterval).Should(Succeed())

	By("waiting for every router node to be Established again")
	assertBGPEstablished(ctx)
}

// labelRouterNode and unlabelRouterNode move one node into and out of
// the set the operator peers, by writing every label in the
// configuration's router node selector.
//
// They read the selector rather than naming bgp_router, because the
// profile a run is given is free to choose its own key and the operator
// only ever sees the selector.
func labelRouterNode(ctx context.Context, name string) {
	patchRouterLabels(ctx, name, false)
}

func unlabelRouterNode(ctx context.Context, name string) {
	patchRouterLabels(ctx, name, true)
}

func patchRouterLabels(ctx context.Context, name string, remove bool) {
	node := &corev1.Node{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, node)).To(Succeed())
	patch := client.MergeFrom(node.DeepCopy())
	for k, v := range bgpConfig.Spec.RouterNodeSelector {
		if remove {
			delete(node.Labels, k)
		} else {
			node.Labels[k] = v
		}
	}
	Expect(k8sClient.Patch(ctx, node, patch)).To(Succeed())
}

// peeringIPs is the set of node addresses the Route Server currently
// peers, for assertions that care which nodes are there rather than what
// each peering says.
func peeringIPs(peerings []observedPeering) []string {
	ips := make([]string, 0, len(peerings))
	for _, p := range peerings {
		ips = append(ips, p.PeerIP)
	}
	return ips
}

// assertBGPEstablished waits until every router node has a session in
// Established to one of the addresses the operator discovered.
//
// The neighbours come from status.peerGroups rather than from the spec:
// the CRD forbids spec.bgp.peerGroups on a cloud platform, so on Azure
// the spec has none to read.
func assertBGPEstablished(ctx context.Context) {
	nodes, err := routerNodes(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(nodes).NotTo(BeEmpty())

	cfg := &networkingapi.BGPCloudConfiguration{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bgpConfig.Name}, cfg)).To(Succeed())
	neighbourAddrs := make(map[string]bool)
	for _, group := range cfg.Status.PeerGroups {
		for _, n := range group.Neighbors {
			neighbourAddrs[n.Address] = true
		}
	}
	Expect(neighbourAddrs).NotTo(BeEmpty(), "status.peerGroups named no neighbours")

	Eventually(func(g Gomega) {
		sessions := &unstructured.UnstructuredList{}
		sessions.SetGroupVersionKind(bgpSessionStateGVK)
		g.Expect(k8sClient.List(ctx, sessions, client.InNamespace(frrNamespace))).To(Succeed())

		established := make(map[string]bool)
		for _, s := range sessions.Items {
			status, _, _ := unstructured.NestedString(s.Object, "status", "bgpStatus")
			peer, _, _ := unstructured.NestedString(s.Object, "status", "peer")
			node, _, _ := unstructured.NestedString(s.Object, "status", "node")
			if status == "Established" && neighbourAddrs[peer] {
				established[node] = true
			}
		}
		for _, n := range nodes {
			g.Expect(established).To(HaveKey(n.Name),
				"node %s has no Established session to the Route Server", n.Name)
		}
	}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
}
