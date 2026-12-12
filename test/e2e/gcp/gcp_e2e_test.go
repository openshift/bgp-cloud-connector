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

package gcp_e2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
	gcpplatform "github.com/openshift/bgp-cloud-connector/internal/platform/gcp"
	e2e "github.com/openshift/bgp-cloud-connector/test/e2e"
)

const (
	frrNamespace           = "openshift-frr-k8s"
	operatorNamespace      = "openshift-bgp-cloud-connector"
	frrConfigNamePrefix    = "bgp-cc-"
	routeAdvertisementName = "bgp-cc-route-advertisements"

	pollInterval = 10 * time.Second

	// The operator writes status once, at the end of a reconcile, so
	// nothing it reports arrives before the cloud work has finished.
	// Measured on 11 September against three router nodes: the spoke
	// alone took about two minutes to reach ACTIVE, and the peers are
	// written in one patch rather than one call each, so GCP is
	// markedly quicker here than Azure.
	reconcileTimeout = 15 * time.Minute

	// Sessions come up only once the spoke is ACTIVE, and the peers are
	// created before it is, so BGP retries for a while after everything
	// else looks finished. Measured: about two minutes from ACTIVE.
	sessionTimeout = 10 * time.Minute

	// Removing the configuration makes the operator delete the peers and
	// the spoke before it clears the finalizer.
	cleanupTimeout = 15 * time.Minute

	// Each diagnostics section gets its own deadline, so an API that
	// stops answering costs one section rather than the job's budget
	// and the report the sections after it would have printed.
	diagnosticsSectionTimeout = 2 * time.Minute
)

var bgpSessionStateGVK = schema.GroupVersionKind{
	Group: "frrk8s.metallb.io", Version: "v1beta1", Kind: "BGPSessionState",
}

var _ = Describe("GCP E2E", Ordered, func() {
	var configCR *networkingapi.BGPCloudConfiguration
	var routingCR *networkingapi.BGPRouting

	// Setup lives here rather than in the first spec so that any spec
	// can be run on its own. Ginkgo runs BeforeAll whatever you focus,
	// so --focus=GCP-03 still gets a cluster with the CRs applied.
	BeforeAll(func(ctx context.Context) {
		By("applying BGPCloudConfiguration CR")
		configCR = bgpConfig.DeepCopy()
		configCR.ResourceVersion = ""
		Expect(k8sClient.Create(ctx, configCR)).To(Succeed())

		By("waiting for config phase=Ready")
		Eventually(func(g Gomega) {
			cfg := &networkingapi.BGPCloudConfiguration{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			g.Expect(cfg.Status.Phase).To(Equal(networkingapi.PhaseReady))
		}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

		By("creating labelled namespace for ClusterUDN")
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: bgpRouting.Spec.Network.Name,
				Labels: map[string]string{
					"k8s.ovn.org/primary-user-defined-network": "",
					"cluster-udn": bgpRouting.Spec.Network.Name,
				},
			},
		}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())

		By("applying BGPRouting CR")
		routingCR = bgpRouting.DeepCopy()
		routingCR.ResourceVersion = ""
		Expect(k8sClient.Create(ctx, routingCR)).To(Succeed())

		By("waiting for routing phase=Ready")
		Eventually(func(g Gomega) {
			rt := &networkingapi.BGPRouting{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: routingCR.Name}, rt)).To(Succeed())
			g.Expect(rt.Status.Phase).To(Equal(networkingapi.PhaseReady))
		}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
	})

	// ---------------------------------------------------------------
	// E2E-GCP-01: the operator discovers the estate and peers with it
	// ---------------------------------------------------------------
	Context("E2E-GCP-01: Full stack reconcile", func() {
		It("should report one peer group, two peers per router node, and forwarding enabled", func(ctx context.Context) {
			By("verifying the discovered plan is one group keyed on the Cloud Router")
			cfg := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			// A GCP subnet is regional and there is one Cloud Router for
			// the region, so every node peers with the same two
			// interface addresses. That is one group here where AWS has
			// one per availability zone.
			Expect(cfg.Status.PeerGroups).To(HaveLen(1),
				"GCP discovery should report a single peer group: the subnet is regional")
			group := cfg.Status.PeerGroups[0]
			Expect(group.Key).To(Equal(bgpConfig.Spec.GCP.CloudRouterName))
			Expect(group.Neighbors).To(HaveLen(2),
				"a Cloud Router presents its redundant pair of interfaces")

			By("verifying the neighbour ASN is the Cloud Router's, and differs from ours")
			router, err := cloudRouter(ctx)
			Expect(err).NotTo(HaveOccurred())
			for _, n := range group.Neighbors {
				Expect(n.Address).NotTo(BeEmpty())
				Expect(n.RemoteASN).To(BeNumerically("==", router.Bgp.Asn))
				Expect(n.RemoteASN).NotTo(BeNumerically("==", bgpConfig.Spec.BGP.LocalASN),
					"the two ASNs must differ or the session is not eBGP")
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

			By("verifying the router appliance spoke is ACTIVE")
			// Nothing can peer with a Cloud Router until its instances
			// belong to a spoke, and GCP caps a spoke at
			// NCCMaxInstancesPerSpoke instances, so the count is derived
			// rather than fixed at one.
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes).NotTo(BeEmpty(), "expected at least one router node")
			wantSpokes := (len(nodes) + gcpplatform.NCCMaxInstancesPerSpoke - 1) / gcpplatform.NCCMaxInstancesPerSpoke

			spokes, err := hubSpokes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(spokes).To(HaveLen(wantSpokes))
			for _, s := range spokes {
				Expect(s.State).To(Equal("ACTIVE"), "spoke %s is %s", s.Name, s.State)
			}

			By("verifying GCP has two peers per router node, one per interface")
			peers, err := managedPeers(ctx)
			Expect(err).NotTo(HaveOccurred())
			// Two interfaces, so two peers per node: a redundant pair,
			// not the one-per-node Azure has.
			Expect(peers).To(HaveLen(len(nodes)*2),
				"one peer per node per Cloud Router interface")

			byName := make(map[string]*compute.RouterBgpPeer, len(peers))
			for _, p := range peers {
				byName[p.Name] = p
			}
			for i := range nodes {
				ip := nodeInternalIP(&nodes[i])
				Expect(ip).NotTo(BeEmpty(), "node %s has no internal address", nodes[i].Name)
				for iface := 0; iface < 2; iface++ {
					// PeerName rather than a reimplementation, so the
					// suite and the operator cannot drift on naming.
					name := gcpplatform.PeerName(clusterID, ip, iface)
					p, ok := byName[name]
					Expect(ok).To(BeTrue(), "no peer %s for node %s", name, nodes[i].Name)
					Expect(p.PeerIpAddress).To(Equal(ip))
					Expect(p.PeerAsn).To(BeNumerically("==", bgpConfig.Spec.BGP.LocalASN))
				}
			}

			By("verifying canIpForward is on for every router node")
			for i := range nodes {
				inst, instErr := instanceFor(ctx, &nodes[i])
				Expect(instErr).NotTo(HaveOccurred())
				Expect(inst.CanIpForward).To(BeTrue(),
					"node %s would drop forwarded packets, and every condition would still be True", nodes[i].Name)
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
	// E2E-GCP-02: a peer removed behind the operator's back
	// ---------------------------------------------------------------
	Context("E2E-GCP-02: Cloud Router peer deleted", func() {
		It("should rebuild the peer and re-establish the session", func(ctx context.Context) {
			peers, err := managedPeers(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(peers).NotTo(BeEmpty())
			victim := peers[0].Name

			// removePeer returns once the patch operation is DONE without
			// error, which is the evidence the peer went. A read after it
			// is not: the operator can reconcile whilst the operation
			// runs and put the peer back before that read happens.
			By("removing peer " + victim + " via the GCP API")
			Expect(removePeer(ctx, victim)).To(Succeed())

			By("waiting for the operator to rebuild it")
			Eventually(func(g Gomega) {
				current, listErr := managedPeers(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				found := false
				for _, p := range current {
					if p.Name == victim {
						found = true
					}
				}
				g.Expect(found).To(BeTrue(), "peer %s was not rebuilt", victim)
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting for the session to re-establish")
			assertBGPEstablished(ctx)
		})
	})

	// ---------------------------------------------------------------
	// E2E-GCP-03: forwarding turned off behind the operator's back
	// ---------------------------------------------------------------
	Context("E2E-GCP-03: canIpForward disabled on a router node", func() {
		It("should enable it again", func(ctx context.Context) {
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes).NotTo(BeEmpty())
			victim := nodes[0]

			By("disabling canIpForward on " + victim.Name)
			Expect(setCanIPForward(ctx, &victim, false)).To(Succeed())

			By("waiting for the operator to put it back")
			// This is the failure that looks healthy: with forwarding
			// off BGP still establishes and every condition stays True
			// while no packet reaches a pod.
			Eventually(func(g Gomega) {
				inst, instErr := instanceFor(ctx, &victim)
				g.Expect(instErr).NotTo(HaveOccurred())
				g.Expect(inst.CanIpForward).To(BeTrue())
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
		})
	})

	// ---------------------------------------------------------------
	// E2E-GCP-04: a router node leaves the selector and comes back
	//
	// The first configuration only ever creates spokes. A change in
	// the router node set is what patches one, so this is the spec
	// that exercises the spoke update and the peer update behind it.
	// ---------------------------------------------------------------
	Context("E2E-GCP-04: Router node leaves and rejoins the selector", func() {
		It("should drop a departing router node from the spoke and the Cloud Router, "+
			"and restore it when the node returns", func(ctx context.Context) {
			routerLeavesAndRejoins(ctx)
		})
	})

	// ---------------------------------------------------------------
	// E2E-GCP-09: the same, with an frr-k8s pod stuck Pending
	//
	// frr-k8s runs on every node, so a node that cannot start its pod
	// leaves one Pending. That must not stop the operator acting on the
	// router nodes whose frr-k8s is running.
	// ---------------------------------------------------------------
	Context("E2E-GCP-09: Router node leaves and rejoins while an frr-k8s pod is stuck Pending", func() {
		It("should still drop the router node from the spoke and the Cloud Router, "+
			"and restore it", func(ctx context.Context) {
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
	// E2E-GCP-06: traffic from outside the cluster
	//
	// Before E2E-GCP-05, which removes everything this needs. The
	// container is Ordered, so position is what decides.
	// ---------------------------------------------------------------
	Context("E2E-GCP-06: Traffic from outside the cluster", func() {
		It("should reach a pod on every worker whose instance forwards, "+
			"from the client VM's own address, and no other", func(ctx context.Context) {
			namespace := bgpRouting.Spec.Network.Name

			By("finding the client VM")
			vm, err := findClientVM(ctx)
			Expect(err).NotTo(HaveOccurred())

			By("running a netexec pod on every worker")
			Expect(e2e.EnsureNetexec(ctx, k8sClient, namespace)).To(Succeed())

			// Each node's expected result comes from its instance as GCP
			// reports it, not from its labels. A pod's reply leaves
			// through its own node's interface with the advertised
			// network's address as its source, and GCP drops that unless
			// the instance has canIpForward. A node that left the router
			// set keeps whatever setting it was given, so labels alone
			// cannot say which nodes answer.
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

			By(fmt.Sprintf("requesting /clientip from every pod via the client VM at %s", vm.address))
			e2e.ProbeAllowingOVNKubeRestart(ctx, k8sClient, workers, 10*time.Minute, 30*time.Second, func(g Gomega) {
				answers, probeErr := probe(ctx, vm, addresses)
				g.Expect(probeErr).NotTo(HaveOccurred())
				g.Expect(e2e.CheckAnswers(dests, answers, vm.address)).To(Succeed())
			})

			// After the probe, so that a run which trips this has already
			// shown whether every pod it could reach answered.
			Expect(e2e.CheckCoverage(dests)).To(Succeed())
		})
	})

	// ---------------------------------------------------------------
	// E2E-GCP-07: forwardingNodeSelector
	//
	// After E2E-GCP-06 and before E2E-GCP-05. 05 removes the CRs this
	// spec needs, and 06 has already waited for the advertised route, so
	// the probe here only waits for the replies. The spec turns
	// canIpForward on for every worker and, as the operator never turns it
	// off, turns it off again when it ends on the workers that started
	// without it. The container is Ordered, so position decides.
	// ---------------------------------------------------------------
	Context("E2E-GCP-07: forwardingNodeSelector", func() {
		It("should answer from every worker once the selector matches them, "+
			"without adding peers or spoke instances", func(ctx context.Context) {
			namespace := bgpRouting.Spec.Network.Name

			By("finding the client VM")
			vm, err := findClientVM(ctx)
			Expect(err).NotTo(HaveOccurred())

			By("making sure a netexec pod is running on every worker")
			Expect(e2e.EnsureNetexec(ctx, k8sClient, namespace)).To(Succeed())

			By("checking that at least one worker instance does not forward yet")
			var initial []e2e.Destination
			Eventually(func(g Gomega) {
				found, findErr := destinations(ctx, namespace)
				g.Expect(findErr).NotTo(HaveOccurred())
				initial = found
			}).WithTimeout(5 * time.Minute).WithPolling(pollInterval).Should(Succeed())
			Expect(slices.ContainsFunc(initial, func(d e2e.Destination) bool { return !d.Forwarding })).To(BeTrue(),
				"every worker instance already forwards, so the selector cannot be seen turning forwarding on; "+
					"run this spec on a cluster where a worker still has canIpForward off")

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

				By("turning canIpForward back off for the workers that started without it")
				for _, name := range restore {
					node := &corev1.Node{}
					Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, node)).To(Succeed())
					Expect(setCanIPForward(ctx, node, false)).To(Succeed())
				}
			})

			beforePeers, err := managedPeerNames(ctx)
			Expect(err).NotTo(HaveOccurred())
			beforeSpokeList, err := hubSpokes(ctx)
			Expect(err).NotTo(HaveOccurred())
			beforeSpokes := spokeInstanceNames(beforeSpokeList)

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

			By("waiting until every worker instance forwards")
			var dests []e2e.Destination
			Eventually(func(g Gomega) {
				found, findErr := destinations(ctx, namespace)
				g.Expect(findErr).NotTo(HaveOccurred())
				g.Expect(found).NotTo(BeEmpty())
				for _, d := range found {
					g.Expect(d.Forwarding).To(BeTrue(), "canIpForward still off on %s", d.Node)
				}
				dests = found
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			// At least one worker must not already be a speaker, or this selector adds nobody.
			routers, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(routers).NotTo(BeEmpty())
			Expect(len(dests)).To(BeNumerically(">", len(routers)))

			// Workers matched only by forwardingNodeSelector must get neither a peer nor a spoke.
			afterPeers, err := managedPeerNames(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(afterPeers).To(ConsistOf(beforePeers))
			afterSpokeList, err := hubSpokes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(spokeInstanceNames(afterSpokeList)).To(ConsistOf(beforeSpokes))

			addresses := make([]string, 0, len(dests))
			workers := make([]string, 0, len(dests))
			for _, d := range dests {
				addresses = append(addresses, d.PodAddress)
				workers = append(workers, d.Node)
			}

			// The advertised prefix is already programmed. The remaining wait is the reply from the other workers.
			By(fmt.Sprintf("requesting /clientip from every pod via the client VM at %s", vm.address))
			e2e.ProbeAllowingOVNKubeRestart(ctx, k8sClient, workers, 5*time.Minute, 30*time.Second, func(g Gomega) {
				answers, probeErr := probe(ctx, vm, addresses)
				g.Expect(probeErr).NotTo(HaveOccurred())
				g.Expect(e2e.CheckAnswers(dests, answers, vm.address)).To(Succeed())
			})
		})
	})

	// ---------------------------------------------------------------
	// E2E-GCP-08: one node cannot enable canIpForward
	//
	// Late in the ordered suite because it deliberately disrupts one
	// established peer. E2E-GCP-05 is the only spec after it and removes
	// the configuration and all managed peers.
	// ---------------------------------------------------------------
	Context("E2E-GCP-08: Isolate canIpForward failure", func() {
		It("should skip only the failed node and recover after the fault is lifted", func(ctx context.Context) {
			By("choosing one established router node as the forwarding failure")
			nodes, err := routerNodes(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(nodes)).To(BeNumerically(">=", 2), "the isolation check needs one failed and one healthy router node")
			victim := nodes[0]
			victimPeers := nodePeerNames(&victim)
			// Every speaker that is not the victim is a control: checking
			// only one would let a reconcile that wrongly removed a third
			// speaker's peers pass the isolation check.
			var controlPeers []string
			for i := 1; i < len(nodes); i++ {
				controlPeers = append(controlPeers, nodePeerNames(&nodes[i])...)
			}
			operatorAccount, err := operatorServiceAccount(ctx)
			Expect(err).NotTo(HaveOccurred())

			cfg := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, cfg)).To(Succeed())
			Expect(cfg.Spec.ForwardingNodeSelector).To(BeEmpty(), "forwarding selector cleanup did not complete")
			originalSelector := maps.Clone(cfg.Spec.ForwardingNodeSelector)
			selectorChanged := false
			faultAttached := false
			var fault *forwardingFault

			DeferCleanup(func(ctx context.Context) {
				// Every restoration is attempted: an assertion failing part
				// way would end the callback and skip the rest, leaving a
				// binding the fault moved put back nowhere.
				var cleanupErrs []error
				if faultAttached {
					By("restoring the operator's role binding")
					// The one restoration nothing re-arms: left undone, the
					// operator stays on the fault role and the next run
					// fails in setup. Retried the way the Compute
					// restorations are; detach re-reads the policy, so a
					// retry is safe whatever the failed attempt wrote.
					if err := retryTransient(func() error { return fault.detach(ctx) }); err != nil {
						cleanupErrs = append(cleanupErrs, fmt.Errorf("restoring the operator's role binding: %w", err))
					}
				}
				if err := setCanIPForward(ctx, &victim, true); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("restoring canIpForward: %w", err))
				}
				if selectorChanged {
					fresh := &networkingapi.BGPCloudConfiguration{}
					if err := k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh); err != nil {
						cleanupErrs = append(cleanupErrs, fmt.Errorf("reading the configuration: %w", err))
					} else {
						patch := client.MergeFrom(fresh.DeepCopy())
						fresh.Spec.ForwardingNodeSelector = maps.Clone(originalSelector)
						if err := k8sClient.Patch(ctx, fresh, patch); err != nil {
							cleanupErrs = append(cleanupErrs, fmt.Errorf("restoring the forwarding selector: %w", err))
						}
					}
				}
				Expect(errors.Join(cleanupErrs...)).NotTo(HaveOccurred())
			})

			before, err := managedPeerNames(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(before).To(ContainElements(victimPeers))
			Expect(before).To(ContainElements(controlPeers))

			By("binding the operator to a role that cannot update instances")
			fault, err = newForwardingFault(ctx, operatorAccount)
			Expect(err).NotTo(HaveOccurred(),
				"the GCP E2E identity needs permission to manage project IAM roles and bindings")
			// Armed before the write: a fault that committed but whose
			// response was lost would otherwise stay in place, because the
			// assertion ends the spec before the flag is set. detach is
			// idempotent, so cleanup is safe whatever the write did.
			faultAttached = true
			Expect(fault.attach(ctx)).To(Succeed())
			Expect(setCanIPForward(ctx, &victim, false)).To(Succeed(), "E2E and operator identities must differ")

			By("changing generation without changing the effective router set")
			patch := client.MergeFrom(cfg.DeepCopy())
			cfg.Spec.ForwardingNodeSelector = maps.Clone(cfg.Spec.RouterNodeSelector)
			// Armed before the write, for the same reason as the fault.
			selectorChanged = true
			Expect(k8sClient.Patch(ctx, cfg, patch)).To(Succeed())
			failureGeneration := cfg.Generation

			By("waiting for the partial cloud pass to report the victim")
			Eventually(func(g Gomega) {
				// Re-arm the fault: the credential operator re-mints the
				// operator's binding on its own schedule, and a repair it
				// managed in between is undone before the next look.
				g.Expect(fault.attach(ctx)).To(Succeed())
				g.Expect(setCanIPForward(ctx, &victim, false)).To(Succeed())
				fresh := &networkingapi.BGPCloudConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh)).To(Succeed())
				g.Expect(fresh.Status.Phase).To(Equal(networkingapi.PhaseDegraded))
				cond := meta.FindStatusCondition(fresh.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal("CloudReconcileFailed"))
				g.Expect(cond.ObservedGeneration).To(Equal(failureGeneration))
				// The message names the GCE instance, which the provider
				// ID carries; the Node's own name only happens to match
				// it on GCP.
				vm, parseErr := gcpplatform.ParseProviderID(victim.Spec.ProviderID)
				g.Expect(parseErr).NotTo(HaveOccurred())
				g.Expect(cond.Message).To(ContainSubstring(vm.Name))
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("waiting for the unsafe victim peers to be removed while the control peers stay")
			Eventually(func(g Gomega) {
				// Re-armed here too, for the same reason as above: a
				// re-minted binding half-way through would let the operator
				// repair the victim and put its peers back. The flag goes
				// with the fault: a victim repaired in between reads as
				// healthy and keeps its peers, and the fault alone cannot
				// put it back among the unsafe.
				g.Expect(fault.attach(ctx)).To(Succeed())
				g.Expect(setCanIPForward(ctx, &victim, false)).To(Succeed())
				current, listErr := managedPeerNames(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				// A repair enables the victim's forwarding before it
				// writes the peers, so a snapshot taken in between would
				// pass vacuously. Only this test sets the flag false and
				// only the controller sets it true, so a false reading
				// after the peer read says forwarding stayed down through
				// the snapshot.
				forwards, fwdErr := instanceForwards(ctx, &victim)
				g.Expect(fwdErr).NotTo(HaveOccurred())
				g.Expect(forwards).To(BeFalse())
				for _, peer := range victimPeers {
					g.Expect(current).NotTo(ContainElement(peer))
				}
				g.Expect(current).To(ContainElements(controlPeers))
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("restoring the operator's role and relying on the degraded retry to recover")
			Expect(fault.detach(ctx)).To(Succeed())
			faultAttached = false

			By("waiting for forwarding, the peers, and Ready status")
			Eventually(func(g Gomega) {
				forwards, fwdErr := instanceForwards(ctx, &victim)
				g.Expect(fwdErr).NotTo(HaveOccurred())
				g.Expect(forwards).To(BeTrue())
				current, listErr := managedPeerNames(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				g.Expect(current).To(ContainElements(victimPeers))
				g.Expect(current).To(ContainElements(controlPeers))
				fresh := &networkingapi.BGPCloudConfiguration{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh)).To(Succeed())
				g.Expect(fresh.Status.Phase).To(Equal(networkingapi.PhaseReady))
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

			By("restoring the original forwarding selector")
			fresh := &networkingapi.BGPCloudConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configCR.Name}, fresh)).To(Succeed())
			patch = client.MergeFrom(fresh.DeepCopy())
			fresh.Spec.ForwardingNodeSelector = maps.Clone(originalSelector)
			Expect(k8sClient.Patch(ctx, fresh, patch)).To(Succeed())
			restoredGeneration := fresh.Generation
			Eventually(func() error {
				return e2e.CloudPassDone(ctx, k8sClient, configCR.Name, restoredGeneration)
			}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())
			selectorChanged = false
		})
	})

	// ---------------------------------------------------------------
	// E2E-GCP-05: deletion order and cleanup
	// ---------------------------------------------------------------
	Context("E2E-GCP-05: Deletion cleanup", func() {
		It("should block config deletion while routing exists, then remove peers and spoke", func(ctx context.Context) {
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
			}).WithTimeout(cleanupTimeout).WithPolling(pollInterval).Should(Succeed())

			By("verifying every peer this cluster owned has gone from the Cloud Router")
			Eventually(func(g Gomega) {
				current, listErr := managedPeers(ctx)
				g.Expect(listErr).NotTo(HaveOccurred())
				g.Expect(current).To(BeEmpty())
			}).WithTimeout(cleanupTimeout).WithPolling(pollInterval).Should(Succeed())

			By("verifying the spoke has gone, so the hub can be deleted")
			// The hub refuses while a spoke is attached, so a spoke left
			// behind is what makes a teardown leak the hub.
			Eventually(func(g Gomega) {
				spokes, spokeErr := hubSpokes(ctx)
				g.Expect(spokeErr).NotTo(HaveOccurred())
				g.Expect(spokes).To(BeEmpty())
			}).WithTimeout(cleanupTimeout).WithPolling(pollInterval).Should(Succeed())

			By("deleting the test namespace")
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bgpRouting.Spec.Network.Name}}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
		})
	})
})

// removePeer takes one BGP peer off the Cloud Router behind the
// operator's back, so a spec can watch it be rebuilt.
//
// A patch replaces the whole peer list, so the remaining peers are sent
// back unchanged rather than the one being removed sent as a deletion:
// that is how the API expresses it, and it is why the operator names
// peers rather than numbering them.
// removePeer drops one peer from the Cloud Router. The read and the
// payload are built inside the retried closure -- a retry that sent a
// list read before the first attempt would delete a peer another writer
// added in between, since the patch replaces the whole array and the
// operator rewrites this list on its own schedule.
func removePeer(ctx context.Context, name string) error {
	var op *compute.Operation
	if err := retryTransient(func() error {
		router, err := cloudRouter(ctx)
		if err != nil {
			return err
		}
		kept := make([]*compute.RouterBgpPeer, 0, len(router.BgpPeers))
		for _, p := range router.BgpPeers {
			if p.Name != name {
				kept = append(kept, p)
			}
		}
		patch := &compute.Router{BgpPeers: kept, ForceSendFields: []string{"BgpPeers"}}
		var callErr error
		op, callErr = computeSvc.Routers.Patch(
			bgpConfig.Spec.GCP.Project, bgpConfig.Spec.GCP.Region,
			bgpConfig.Spec.GCP.CloudRouterName, patch).Context(ctx).Do()
		return callErr
	}); err != nil {
		return err
	}
	return waitRegionOp(ctx, op)
}

// routerLeavesAndRejoins takes the router labels off one router node, waits
// for its instance and peers to go and the others to stay, puts the labels
// back, and waits for them to return and every router node to be Established.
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
	victimVM, err := gcpplatform.ParseProviderID(victim.Spec.ProviderID)
	Expect(err).NotTo(HaveOccurred())
	victimPeers := nodePeerNames(&victim)

	survivorVMs := make([]string, 0, len(nodes)-1)
	var survivorPeers []string
	for i := range nodes[1:] {
		vm, vmErr := gcpplatform.ParseProviderID(nodes[1:][i].Spec.ProviderID)
		Expect(vmErr).NotTo(HaveOccurred())
		survivorVMs = append(survivorVMs, vm.Name)
		survivorPeers = append(survivorPeers, nodePeerNames(&nodes[1:][i])...)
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

	By("waiting for its instance and peers to go, and for the others to stay")
	Eventually(func(g Gomega) {
		spokes, listErr := hubSpokes(ctx)
		g.Expect(listErr).NotTo(HaveOccurred())
		linked := spokeInstanceNames(spokes)
		g.Expect(linked).NotTo(ContainElement(victimVM.Name),
			"a spoke still links %s, which is no longer a router node", victim.Name)
		g.Expect(linked).To(ContainElements(survivorVMs),
			"unlabelling one node took other instances out of the spokes")

		names, peerErr := managedPeerNames(ctx)
		g.Expect(peerErr).NotTo(HaveOccurred())
		for _, peer := range victimPeers {
			g.Expect(names).NotTo(ContainElement(peer),
				"the Cloud Router still has peer %s for %s, which is no longer a router node", peer, victim.Name)
		}
		g.Expect(names).To(ContainElements(survivorPeers),
			"unlabelling one node took other nodes' peers with it")
	}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

	By("putting the router labels back on " + victim.Name)
	labelRouterNode(ctx, victim.Name)

	By("waiting for its instance and peers to come back")
	Eventually(func(g Gomega) {
		spokes, listErr := hubSpokes(ctx)
		g.Expect(listErr).NotTo(HaveOccurred())
		g.Expect(spokeInstanceNames(spokes)).To(ContainElement(victimVM.Name),
			"no spoke links %s again", victim.Name)

		names, peerErr := managedPeerNames(ctx)
		g.Expect(peerErr).NotTo(HaveOccurred())
		g.Expect(names).To(ContainElements(victimPeers),
			"the Cloud Router has not peered %s again", victim.Name)
	}).WithTimeout(reconcileTimeout).WithPolling(pollInterval).Should(Succeed())

	By("waiting for every router node to be Established again")
	assertBGPEstablished(ctx)
}

// labelRouterNode and unlabelRouterNode move one node into and out of
// the set the operator peers, by writing every label in the
// configuration's router node selector.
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

// nodePeerNames is the pair of Cloud Router peers the operator names
// for a node, one per interface.
func nodePeerNames(node *corev1.Node) []string {
	ip := nodeInternalIP(node)
	Expect(ip).NotTo(BeEmpty(), "node %s has no internal address", node.Name)
	return []string{
		gcpplatform.PeerName(clusterID, ip, 0),
		gcpplatform.PeerName(clusterID, ip, 1),
	}
}

// managedPeerNames lists the names of this cluster's peers on the Cloud
// Router.
func managedPeerNames(ctx context.Context) ([]string, error) {
	peers, err := managedPeers(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(peers))
	for _, p := range peers {
		names = append(names, p.Name)
	}
	return names, nil
}

// instanceForwards reports the node's GCE instance and its canIpForward
// flag, so a poll can reject a peer snapshot taken while the controller
// was repairing the victim: a repair enables forwarding before it writes
// the peers.
func instanceForwards(ctx context.Context, node *corev1.Node) (bool, error) {
	vm, err := gcpplatform.ParseProviderID(node.Spec.ProviderID)
	if err != nil {
		return false, err
	}
	instance, err := computeSvc.Instances.Get(vm.Project, vm.Zone, vm.Name).Context(ctx).Do()
	if err != nil {
		return false, err
	}
	return instance.CanIpForward, nil
}

// setCanIPForward rewrites the flag on a node's instance, so a spec can
// turn it off and watch the operator put it back.
func setCanIPForward(ctx context.Context, node *corev1.Node, enabled bool) error {
	vm, err := gcpplatform.ParseProviderID(node.Spec.ProviderID)
	if err != nil {
		return err
	}
	// The whole instance goes back, not a stripped-down one, and the
	// disruption policy is named. Sending three fields and no policy is
	// answered with a bare 503 rather than a useful 400, which reads as
	// a flaky cloud and is not: it failed the same way twice, four
	// retries apart, on an instance that was RUNNING and idle.
	//
	// This is what EnsureCanIPForward does, and the spec perturbs the
	// estate the same way the operator changes it so that the only
	// difference between them is the value. The read sits inside the
	// retry with the write it feeds: an update changes the instance's
	// fingerprint, so an attempt after a committed one must re-read or
	// be refused as stale.
	var op *compute.Operation
	if err := retryTransient(func() error {
		inst, err := computeSvc.Instances.Get(vm.Project, vm.Zone, vm.Name).Context(ctx).Do()
		if err != nil {
			return err
		}
		inst.CanIpForward = enabled
		var callErr error
		op, callErr = computeSvc.Instances.Update(vm.Project, vm.Zone, vm.Name, inst).
			MostDisruptiveAllowedAction("REFRESH").
			Context(ctx).Do()
		return callErr
	}); err != nil {
		return err
	}
	return waitZoneOp(ctx, vm.Zone, op)
}

func operatorServiceAccount(ctx context.Context) (string, error) {
	request := &unstructured.Unstructured{}
	request.SetGroupVersionKind(gcpplatform.CredentialsRequestGVK)
	if err := k8sClient.Get(ctx, types.NamespacedName{
		Name: gcpplatform.CredentialsRequestName, Namespace: gcpplatform.CredentialsRequestNamespace,
	}, request); err != nil {
		return "", err
	}
	email, _, _ := unstructured.NestedString(request.Object, "spec", "providerSpec", "serviceAccountEmail")
	if email != "" {
		return email, nil
	}
	account, _, _ := unstructured.NestedString(request.Object, "status", "providerStatus", "serviceAccountID")
	if account == "" {
		return "", errors.New("operator CredentialsRequest does not name a service account")
	}
	return account + "@" + bgpConfig.Spec.GCP.Project + ".iam.gserviceaccount.com", nil
}

// retryTransient retries a call GCP refused for its own reasons.
//
// These helpers are how a spec perturbs the estate so it can watch the
// operator repair it; they are setup, not the thing under test. Failing
// a spec because Google returned a 503 tells you nothing about the
// operator and makes the suite flaky. Observed: "Error 503: Internal
// error. Please try again", on an Instances.Update, with the cluster
// entirely healthy either side of it.
//
// Server-side refusals, throttling, and transport failures are retried;
// a wrong request stays a failure, and a cancelled context is not. The
// callers re-read before writing, so a retry is safe whatever the last
// attempt did.
func retryTransient(call func() error) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if err = call(); err == nil {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code < 500 && apiErr.Code != 429 {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 5 * time.Second)
	}
	return err
}

func waitRegionOp(ctx context.Context, op *compute.Operation) error {
	return waitOp(ctx, func() (*compute.Operation, error) {
		return computeSvc.RegionOperations.Get(
			bgpConfig.Spec.GCP.Project, bgpConfig.Spec.GCP.Region, op.Name).Context(ctx).Do()
	})
}

func waitZoneOp(ctx context.Context, zone string, op *compute.Operation) error {
	return waitOp(ctx, func() (*compute.Operation, error) {
		return computeSvc.ZoneOperations.Get(
			bgpConfig.Spec.GCP.Project, zone, op.Name).Context(ctx).Do()
	})
}

func waitOp(ctx context.Context, get func() (*compute.Operation, error)) error {
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		op, err := get()
		if err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				return fmt.Errorf("operation failed: %s", op.Error.Errors[0].Message)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("operation did not finish within five minutes")
}

// assertBGPEstablished waits until every router node has a session in
// Established to every address the operator discovered.
//
// The neighbours come from status.peerGroups rather than from the spec:
// the CRD forbids spec.bgp.peerGroups on a cloud platform, so on GCP the
// spec has none to read.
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

		var names []string
		for _, n := range nodes {
			names = append(names, n.Name)
		}
		g.Expect(sessionsMissing(sessions.Items, names, neighbourAddrs)).To(BeEmpty(),
			"router nodes without an Established session to the Cloud Router")
	}).WithTimeout(sessionTimeout).WithPolling(pollInterval).Should(Succeed())
}

// sessionsMissing lists, as "node -> neighbour", every router node and
// discovered neighbour with no Established session between them. Each
// node peers with both interfaces of the Cloud Router's redundant pair,
// so one session per node is half the redundancy, not a pass.
func sessionsMissing(sessions []unstructured.Unstructured, nodes []string, neighbours map[string]bool) []string {
	established := make(map[string]bool)
	for _, s := range sessions {
		status, _, _ := unstructured.NestedString(s.Object, "status", "bgpStatus")
		peer, _, _ := unstructured.NestedString(s.Object, "status", "peer")
		node, _, _ := unstructured.NestedString(s.Object, "status", "node")
		if status == "Established" {
			established[node+" -> "+peer] = true
		}
	}
	addrs := slices.Sorted(maps.Keys(neighbours))
	var missing []string
	for _, node := range nodes {
		for _, addr := range addrs {
			if !established[node+" -> "+addr] {
				missing = append(missing, node+" -> "+addr)
			}
		}
	}
	return missing
}
