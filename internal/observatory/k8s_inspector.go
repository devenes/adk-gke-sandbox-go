package observatory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	appsv1client "k8s.io/client-go/kubernetes/typed/apps/v1"
	"k8s.io/client-go/tools/clientcmd"
	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

const (
	MaxWarmPoolReplicas = 25
)

type observedClaimRecord struct {
	uid           string
	createdAt     time.Time
	readyAt       time.Time
	launchType    string
	strategy      string
	readyRecorded bool
}

// ClusterInspector queries live GKE Agent Sandbox resources and updates Prometheus gauges.
type ClusterInspector struct {
	cfg          config.Config
	k8s          *k8ssandbox.K8sHelper
	appsClient   appsv1client.AppsV1Interface
	recorder     *metrics.Recorder
	localRuntime bool
	contextName  string

	mu               sync.Mutex
	startedAt        time.Time
	lastActiveClaims int
	observedClaims   map[string]observedClaimRecord
}

// NewClusterInspector creates a ClusterInspector backed by a shared K8sHelper (or in local-runtime/disconnected mode when k8s is nil).
func NewClusterInspector(cfg config.Config, k8s *k8ssandbox.K8sHelper, recorder *metrics.Recorder, localRuntime bool) *ClusterInspector {
	var appsCS appsv1client.AppsV1Interface
	if k8s != nil && k8s.RestConfig != nil {
		appsCS, _ = appsv1client.NewForConfig(k8s.RestConfig)
	}
	ctxName := resolveCurrentContextName()
	return &ClusterInspector{
		cfg:            cfg,
		k8s:            k8s,
		appsClient:     appsCS,
		recorder:       recorder,
		localRuntime:   localRuntime,
		contextName:    ctxName,
		startedAt:      time.Now().UTC(),
		observedClaims: make(map[string]observedClaimRecord),
	}
}

// LastActiveClaims returns the most recently observed active SandboxClaim count in the namespace.
func (ci *ClusterInspector) LastActiveClaims() int {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return ci.lastActiveClaims
}

func resolveCurrentContextName() string {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rawCfg, err := rules.Load()
	if err != nil || rawCfg == nil {
		return "in-cluster"
	}
	if strings.TrimSpace(rawCfg.CurrentContext) != "" {
		return strings.TrimSpace(rawCfg.CurrentContext)
	}
	return "in-cluster"
}

// ParseGKEContextName extracts projectID, location, and clusterName from a standard
// gcloud GKE kubeconfig context name ("gke_<project>_<location>_<cluster>").
func ParseGKEContextName(ctxName string) (projectID, location, clusterName string, ok bool) {
	trimmed := strings.TrimSpace(ctxName)
	if !strings.HasPrefix(trimmed, "gke_") {
		return "", "", "", false
	}
	parts := strings.SplitN(trimmed, "_", 4)
	if len(parts) != 4 {
		return "", "", "", false
	}
	proj, loc, cluster := strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2]), strings.TrimSpace(parts[3])
	if proj == "" || loc == "" || cluster == "" {
		return "", "", "", false
	}
	if config.IsPlaceholderProjectID(proj) {
		return "", loc, cluster, false
	}
	return proj, loc, cluster, true
}

// Inspect returns a full ClusterOverview snapshot of the namespace.
func (ci *ClusterInspector) Inspect(ctx context.Context, activeRunID string) ClusterOverview {
	now := time.Now().UTC()
	projectID := strings.TrimSpace(ci.cfg.ProjectID)
	if config.IsPlaceholderProjectID(projectID) {
		projectID = ""
	}
	location := strings.TrimSpace(ci.cfg.Location)
	clusterName := "adk-sandbox-autopilot"

	if ctxProj, ctxLoc, ctxCluster, ok := ParseGKEContextName(ci.contextName); ok {
		if !ci.localRuntime && projectID == "" {
			projectID = ctxProj
		}
		if !ci.localRuntime && location == "" {
			location = ctxLoc
		}
		if ctxCluster != "" {
			clusterName = ctxCluster
		}
	} else if parts := strings.SplitN(strings.TrimSpace(ci.contextName), "_", 4); len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
		clusterName = strings.TrimSpace(parts[3])
	}

	overview := ClusterOverview{
		Connected:    false,
		Mode:         "disconnected",
		ProjectID:    projectID,
		Location:     location,
		ClusterName:  clusterName,
		Context:      ci.contextName,
		Namespace:    ci.cfg.SandboxNamespace,
		GeminiModel:  ci.cfg.GeminiModel,
		CapturedAt:   now,
		WarmPools:    []WarmPoolInfo{},
		Templates:    []TemplateInfo{},
		Sandboxes:    []SandboxResourceItem{},
		Claims:       []ClaimResourceItem{},
		Pods:         []PodResourceItem{},
		RecentEvents: []KubeEventItem{},
		ActiveRunID:  activeRunID,
	}

	if ci.localRuntime {
		overview.Connected = true
		overview.Mode = "local-runtime"
		overview.StatusMessage = "In-process simulated Go sandbox runtime active (no GKE cluster required)"
		overview.AgentDeployment = loadtest.WorkloadStatus{
			Name:          "adk-agent (local)",
			ReadyReplicas: 1,
			TotalReplicas: 1,
			Healthy:       true,
		}
		overview.RouterDeployment = loadtest.WorkloadStatus{
			Name:          "sandbox-router (local)",
			ReadyReplicas: 1,
			TotalReplicas: 1,
			Healthy:       true,
		}
		overview.WarmPools = []WarmPoolInfo{
			{
				Name:         ci.cfg.WarmPoolName,
				Namespace:    ci.cfg.SandboxNamespace,
				TemplateName: ci.cfg.TemplateName,
				Desired:      2,
				Ready:        2,
				Available:    2,
				PoolRole:     "warm-pool",
				CreatedAt:    now.Add(-10 * time.Minute),
			},
			{
				Name:         ci.cfg.ColdPoolName,
				Namespace:    ci.cfg.SandboxNamespace,
				TemplateName: ci.cfg.TemplateName,
				Desired:      0,
				Ready:        0,
				Available:    0,
				PoolRole:     "cold-pool",
				CreatedAt:    now.Add(-10 * time.Minute),
			},
		}
		overview.SandboxSummary = SandboxLifecycleSummary{
			TotalSandboxes: 2,
			ReadySandboxes: 2,
			WarmIdle:       2,
			TotalPods:      4,
			RunningPods:    4,
			GvisorNodes:    1,
			TotalNodes:     1,
		}
		return overview
	}

	if ci.k8s == nil || ci.k8s.CoreClient == nil {
		overview.StatusMessage = "Kubernetes client not initialized; verify kubeconfig or in-cluster credentials"
		return overview
	}

	qCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	ns := ci.cfg.SandboxNamespace

	// 1. List Pods in namespace first (both to verify connectivity and to correlate with Sandboxes and Deployments).
	podList, err := ci.k8s.CoreClient.Pods(ns).List(qCtx, metav1.ListOptions{})
	if err != nil {
		overview.StatusMessage = fmt.Sprintf("Failed to query GKE namespace %q: %v", ns, err)
		return overview
	}
	overview.Connected = true
	overview.Mode = "live-gke"
	overview.StatusMessage = fmt.Sprintf("Connected to GKE cluster %s (%s)", clusterName, ns)

	podsByName := make(map[string]*corev1.Pod, len(podList.Items))
	runningPods := 0
	pendingPods := 0
	nodeSet := make(map[string]struct{})
	gvisorNodeSet := make(map[string]struct{})

	for i := range podList.Items {
		p := &podList.Items[i]
		podsByName[p.Name] = p
		if p.Spec.NodeName != "" {
			nodeSet[p.Spec.NodeName] = struct{}{}
			if p.Spec.RuntimeClassName != nil && *p.Spec.RuntimeClassName == "gvisor" {
				gvisorNodeSet[p.Spec.NodeName] = struct{}{}
			}
		}
		switch p.Status.Phase {
		case corev1.PodRunning:
			runningPods++
		case corev1.PodPending:
			pendingPods++
		}
		overview.Pods = append(overview.Pods, buildPodResourceItem(p))
	}
	slices.SortFunc(overview.Pods, func(a, b PodResourceItem) int {
		return cmp.Compare(a.Name, b.Name)
	})

	// 2. Inspect Deployments (adk-agent & sandbox-router).
	overview.AgentDeployment = ci.inspectDeployment(qCtx, ns, "adk-agent", podList.Items)
	overview.RouterDeployment = ci.inspectDeployment(qCtx, ns, "sandbox-router", podList.Items)

	// 3. Inspect SandboxTemplates.
	if ci.k8s.ExtensionsClient != nil {
		if tplList, tplErr := ci.k8s.ExtensionsClient.SandboxTemplates(ns).List(qCtx, metav1.ListOptions{}); tplErr == nil && tplList != nil {
			for _, tpl := range tplList.Items {
				rcName := ""
				if tpl.Spec.PodTemplate.Spec.RuntimeClassName != nil {
					rcName = *tpl.Spec.PodTemplate.Spec.RuntimeClassName
				}
				var img, cpuReq, cpuLim, memReq, memLim string
				if len(tpl.Spec.PodTemplate.Spec.Containers) > 0 {
					c := tpl.Spec.PodTemplate.Spec.Containers[0]
					img = c.Image
					if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
						cpuReq = q.String()
					}
					if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
						cpuLim = q.String()
					}
					if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
						memReq = q.String()
					}
					if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
						memLim = q.String()
					}
				}
				automount := false
				if tpl.Spec.PodTemplate.Spec.AutomountServiceAccountToken != nil {
					automount = *tpl.Spec.PodTemplate.Spec.AutomountServiceAccountToken
				}
				overview.Templates = append(overview.Templates, TemplateInfo{
					Name:               tpl.Name,
					Namespace:          tpl.Namespace,
					RuntimeClassName:   rcName,
					Image:              img,
					CPURequest:         cpuReq,
					CPULimit:           cpuLim,
					MemoryRequest:      memReq,
					MemoryLimit:        memLim,
					NetworkPolicyMode:  string(tpl.Spec.NetworkPolicyManagement),
					EnvInjectionPolicy: string(tpl.Spec.EnvVarsInjectionPolicy),
					AutomountToken:     automount,
					Labels:             tpl.Labels,
					CreatedAt:          tpl.CreationTimestamp.UTC(),
				})
			}
		}
	}

	// 4. Inspect SandboxClaims.
	claimsByName := make(map[string]ClaimResourceItem)
	claimsBySandbox := make(map[string]ClaimResourceItem)
	if ci.k8s.ExtensionsClient != nil {
		if claimList, clErr := ci.k8s.ExtensionsClient.SandboxClaims(ns).List(qCtx, metav1.ListOptions{}); clErr == nil && claimList != nil {
			for _, cl := range claimList.Items {
				ready := false
				reason := ""
				var conds []ConditionItem
				for _, c := range cl.Status.Conditions {
					conds = append(conds, ConditionItem{
						Type:               c.Type,
						Status:             string(c.Status),
						Reason:             c.Reason,
						Message:            c.Message,
						LastTransitionTime: c.LastTransitionTime.UTC(),
					})
					if c.Type == "Ready" {
						ready = c.Status == metav1.ConditionTrue
						reason = c.Reason
					}
				}
				sbName := cl.Status.SandboxStatus.Name
				launchType := ""
				if cl.Spec.WarmPoolRef.Name == ci.cfg.ColdPoolName {
					launchType = "cold"
				} else if sbName != "" {
					if sbName == cl.Name {
						launchType = "cold"
					} else {
						launchType = "warm"
					}
				}
				createdAt := cl.CreationTimestamp.UTC()
				item := ClaimResourceItem{
					Name:         cl.Name,
					Namespace:    cl.Namespace,
					UID:          string(cl.UID),
					CreatedAt:    createdAt,
					AgeSec:       roundOneDecimal(now.Sub(createdAt).Seconds()),
					WarmPoolName: cl.Spec.WarmPoolRef.Name,
					SandboxName:  sbName,
					LaunchType:   launchType,
					Ready:        ready,
					StatusReason: reason,
					RunID:        cl.Labels["observatory.adk.dev/run-id"],
					TaskID:       cl.Labels["observatory.adk.dev/task-id"],
					Strategy:     cl.Labels["observatory.adk.dev/strategy"],
					Labels:       cl.Labels,
					Conditions:   conds,
				}
				overview.Claims = append(overview.Claims, item)
				claimsByName[item.Name] = item
				if sbName != "" {
					claimsBySandbox[sbName] = item
				}
			}
			slices.SortFunc(overview.Claims, func(a, b ClaimResourceItem) int {
				return cmp.Compare(a.Name, b.Name)
			})
		}
	}

	// 5. Inspect Sandboxes and classify into mutually exclusive lifecycle states.
	var summary SandboxLifecycleSummary
	summary.ActiveClaims = len(overview.Claims)
	summary.TotalPods = len(overview.Pods)
	summary.RunningPods = runningPods
	summary.PendingPods = pendingPods
	summary.TotalNodes = len(nodeSet)
	summary.GvisorNodes = len(gvisorNodeSet)

	warmIdleByPool := make(map[string]int)
	replenishingByPool := make(map[string]int)

	if ci.k8s.AgentsClient != nil {
		if sbList, sbErr := ci.k8s.AgentsClient.Sandboxes(ns).List(qCtx, metav1.ListOptions{}); sbErr == nil && sbList != nil {
			for _, sb := range sbList.Items {
				summary.TotalSandboxes++
				ready := false
				var sandboxReadyAt *time.Time
				var conds []ConditionItem
				for _, c := range sb.Status.Conditions {
					t := c.LastTransitionTime.UTC()
					conds = append(conds, ConditionItem{
						Type:               c.Type,
						Status:             string(c.Status),
						Reason:             c.Reason,
						Message:            c.Message,
						LastTransitionTime: t,
					})
					if c.Type == "Ready" && c.Status == metav1.ConditionTrue {
						ready = true
						sandboxReadyAt = &t
					}
				}
				if ready {
					summary.ReadySandboxes++
				} else {
					summary.UnreadySandboxes++
				}

				ownerKind := ""
				ownerName := ""
				for _, ref := range sb.OwnerReferences {
					ownerKind = ref.Kind
					ownerName = ref.Name
					break
				}

				launchType := strings.TrimSpace(sb.Labels["agents.x-k8s.io/launch-type"])
				claimName := ""
				warmPoolName := ""
				runID := sb.Labels["observatory.adk.dev/run-id"]
				taskID := sb.Labels["observatory.adk.dev/task-id"]

				if ownerKind == "SandboxClaim" {
					claimName = ownerName
					if cl, ok := claimsByName[claimName]; ok {
						warmPoolName = cl.WarmPoolName
						if runID == "" {
							runID = cl.RunID
						}
						if taskID == "" {
							taskID = cl.TaskID
						}
						if launchType == "" {
							launchType = cl.LaunchType
						}
					}
					if launchType == "" {
						if sb.Name == claimName {
							launchType = "cold"
						} else {
							launchType = "warm"
						}
					}
				} else if ownerKind == "SandboxWarmPool" {
					warmPoolName = ownerName
					if launchType == "" {
						launchType = "pool"
					}
				} else if cl, ok := claimsBySandbox[sb.Name]; ok {
					ownerKind = "SandboxClaim"
					ownerName = cl.Name
					claimName = cl.Name
					warmPoolName = cl.WarmPoolName
					if launchType == "" {
						launchType = cl.LaunchType
					}
				}

				var lifecycleState, statusLabel string
				if sb.DeletionTimestamp != nil {
					lifecycleState = "terminating"
					statusLabel = "Terminating"
					summary.Terminating++
				} else if ownerKind == "SandboxClaim" {
					if launchType == "cold" {
						if ready {
							lifecycleState = "claimed-cold"
							statusLabel = "Claimed (Cold)"
							summary.ClaimedCold++
						} else {
							lifecycleState = "provisioning-cold"
							statusLabel = "Provisioning (Cold)"
							summary.ProvisioningCold++
						}
					} else {
						lifecycleState = "claimed-warm"
						statusLabel = "Claimed (Warm)"
						summary.ClaimedWarm++
					}
				} else {
					// Owned by SandboxWarmPool (unclaimed pool capacity)
					if ready {
						lifecycleState = "warm-idle"
						statusLabel = "Warm Pool Ready"
						summary.WarmIdle++
						warmIdleByPool[warmPoolName]++
					} else {
						lifecycleState = "replenishing"
						statusLabel = "Warm Pool Replenishing"
						summary.Replenishing++
						replenishingByPool[warmPoolName]++
					}
				}

				podName := sb.Name
				if annPod := strings.TrimSpace(sb.Annotations["agents.x-k8s.io/pod-name"]); annPod != "" {
					podName = annPod
				}
				var podPhase, podIP, nodeName, rcName string
				var podSchedAt, containerReadyAt *time.Time
				if pod, ok := podsByName[podName]; ok {
					podPhase = string(pod.Status.Phase)
					podIP = pod.Status.PodIP
					nodeName = pod.Spec.NodeName
					if pod.Spec.RuntimeClassName != nil {
						rcName = *pod.Spec.RuntimeClassName
					}
					for _, pc := range pod.Status.Conditions {
						if pc.Status != corev1.ConditionTrue || pc.LastTransitionTime.IsZero() {
							continue
						}
						t := pc.LastTransitionTime.UTC()
						switch pc.Type {
						case corev1.PodScheduled:
							podSchedAt = &t
						case corev1.ContainersReady:
							containerReadyAt = &t
						}
					}
				}

				createdAt := sb.CreationTimestamp.UTC()
				overview.Sandboxes = append(overview.Sandboxes, SandboxResourceItem{
					Name:             sb.Name,
					Namespace:        sb.Namespace,
					UID:              string(sb.UID),
					CreatedAt:        createdAt,
					AgeSec:           roundOneDecimal(now.Sub(createdAt).Seconds()),
					Ready:            ready,
					LifecycleState:   lifecycleState,
					StatusLabel:      statusLabel,
					LaunchType:       launchType,
					OwnerKind:        ownerKind,
					OwnerName:        ownerName,
					ClaimName:        claimName,
					WarmPoolName:     warmPoolName,
					TemplateName:     ci.cfg.TemplateName,
					PodName:          podName,
					PodPhase:         podPhase,
					PodIP:            podIP,
					NodeName:         nodeName,
					RuntimeClassName: rcName,
					ServiceFQDN:      sb.Status.ServiceFQDN,
					RunID:            runID,
					TaskID:           taskID,
					PodScheduledAt:   podSchedAt,
					ContainerReadyAt: containerReadyAt,
					SandboxReadyAt:   sandboxReadyAt,
					Labels:           sb.Labels,
					Annotations:      sb.Annotations,
					Conditions:       conds,
				})
			}
			slices.SortFunc(overview.Sandboxes, func(a, b SandboxResourceItem) int {
				return cmp.Compare(a.Name, b.Name)
			})
		}
	}

	overview.SandboxSummary = summary
	ci.recordExternalClaimMetrics(now, activeRunID, overview.Claims)
	if ci.recorder != nil {
		ci.recorder.SetClusterSandboxMetrics(
			summary.WarmIdle,
			summary.ClaimedWarm,
			summary.ClaimedCold,
			summary.UnreadySandboxes,
			summary.ActiveClaims,
		)
	}

	// 6. Inspect SandboxWarmPools.
	if ci.k8s.ExtensionsClient != nil {
		if wpList, wpErr := ci.k8s.ExtensionsClient.SandboxWarmPools(ns).List(qCtx, metav1.ListOptions{}); wpErr == nil && wpList != nil {
			for _, wp := range wpList.Items {
				desired := 0
				if wp.Spec.Replicas != nil {
					desired = int(*wp.Spec.Replicas)
				}
				ready := int(wp.Status.ReadyReplicas)
				avail := warmIdleByPool[wp.Name]
				if avail == 0 && ready > 0 {
					avail = ready
				}
				repl := replenishingByPool[wp.Name]
				if desired > avail && repl == 0 {
					repl = desired - avail
				}
				role := "warm-pool"
				if wp.Name == ci.cfg.ColdPoolName || desired == 0 {
					role = "cold-pool"
				}
				overview.WarmPools = append(overview.WarmPools, WarmPoolInfo{
					Name:         wp.Name,
					Namespace:    wp.Namespace,
					TemplateName: wp.Spec.TemplateRef.Name,
					Desired:      desired,
					Ready:        ready,
					Available:    avail,
					Replenishing: repl,
					PoolRole:     role,
					Labels:       wp.Labels,
					CreatedAt:    wp.CreationTimestamp.UTC(),
				})
				if ci.recorder != nil {
					ci.recorder.SetWarmPoolMetrics(wp.Name, desired, ready, avail, repl)
				}
			}
			slices.SortFunc(overview.WarmPools, func(a, b WarmPoolInfo) int {
				return cmp.Compare(a.Name, b.Name)
			})
		}
	}

	// 7. Inspect recent Kubernetes Events in namespace.
	if evList, evErr := ci.k8s.CoreClient.Events(ns).List(qCtx, metav1.ListOptions{}); evErr == nil && evList != nil {
		items := make([]KubeEventItem, 0, len(evList.Items))
		for _, ev := range evList.Items {
			ts := ev.LastTimestamp.UTC()
			if ts.IsZero() && !ev.EventTime.IsZero() {
				ts = ev.EventTime.UTC()
			}
			if ts.IsZero() {
				ts = ev.CreationTimestamp.UTC()
			}
			items = append(items, KubeEventItem{
				Timestamp:  ts,
				Type:       ev.Type,
				Reason:     ev.Reason,
				ObjectKind: ev.InvolvedObject.Kind,
				ObjectName: ev.InvolvedObject.Name,
				Message:    ev.Message,
				Count:      ev.Count,
			})
		}
		slices.SortFunc(items, func(a, b KubeEventItem) int {
			return b.Timestamp.Compare(a.Timestamp)
		})
		if len(items) > 60 {
			items = items[:60]
		}
		overview.RecentEvents = items
	}

	return overview
}

// ScaleWarmPool updates the desired replicas on the configured SandboxWarmPool within safe bounds [0, MaxWarmPoolReplicas].
func (ci *ClusterInspector) ScaleWarmPool(ctx context.Context, poolName string, replicas int) (*WarmPoolInfo, error) {
	if replicas < 0 || replicas > MaxWarmPoolReplicas {
		return nil, fmt.Errorf("warm pool replicas must be between 0 and %d (got %d)", MaxWarmPoolReplicas, replicas)
	}
	if strings.TrimSpace(poolName) == "" {
		poolName = ci.cfg.WarmPoolName
	}
	if ci.localRuntime {
		return &WarmPoolInfo{
			Name:         poolName,
			Namespace:    ci.cfg.SandboxNamespace,
			TemplateName: ci.cfg.TemplateName,
			Desired:      replicas,
			Ready:        replicas,
			Available:    replicas,
			PoolRole:     "warm-pool",
			CreatedAt:    time.Now().UTC(),
		}, nil
	}
	if ci.k8s == nil || ci.k8s.ExtensionsClient == nil {
		return nil, errors.New("kubernetes ExtensionsClient is not connected")
	}

	ns := ci.cfg.SandboxNamespace
	wp, err := ci.k8s.ExtensionsClient.SandboxWarmPools(ns).Get(ctx, poolName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get SandboxWarmPool %s/%s: %w", ns, poolName, err)
	}
	rep32 := int32(replicas)
	wp.Spec.Replicas = &rep32
	updated, err := ci.k8s.ExtensionsClient.SandboxWarmPools(ns).Update(ctx, wp, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("update SandboxWarmPool %s/%s replicas=%d: %w", ns, poolName, replicas, err)
	}

	updatedDesired := replicas
	if updated.Spec.Replicas != nil {
		updatedDesired = int(*updated.Spec.Replicas)
	}
	return &WarmPoolInfo{
		Name:         updated.Name,
		Namespace:    updated.Namespace,
		TemplateName: updated.Spec.TemplateRef.Name,
		Desired:      updatedDesired,
		Ready:        int(updated.Status.ReadyReplicas),
		Available:    int(updated.Status.ReadyReplicas),
		PoolRole:     "warm-pool",
		Labels:       updated.Labels,
		CreatedAt:    updated.CreationTimestamp.UTC(),
	}, nil
}

func (ci *ClusterInspector) inspectDeployment(ctx context.Context, ns, name string, pods []corev1.Pod) loadtest.WorkloadStatus {
	ws := loadtest.WorkloadStatus{Name: name}
	if ci.appsClient != nil {
		if d, err := ci.appsClient.Deployments(ns).Get(ctx, name, metav1.GetOptions{}); err == nil && d != nil {
			if d.Spec.Replicas != nil {
				ws.TotalReplicas = int(*d.Spec.Replicas)
			}
			ws.ReadyReplicas = int(d.Status.ReadyReplicas)
		}
	}
	for _, p := range pods {
		if p.Labels["app.kubernetes.io/name"] != name {
			continue
		}
		for _, cs := range p.Status.ContainerStatuses {
			ws.RestartCount += int(cs.RestartCount)
		}
	}
	ws.Healthy = ws.TotalReplicas > 0 && ws.ReadyReplicas == ws.TotalReplicas
	return ws
}

func buildPodResourceItem(p *corev1.Pod) PodResourceItem {
	ready := false
	var podSchedAt, containerReadyAt *time.Time
	var conds []ConditionItem
	for _, c := range p.Status.Conditions {
		t := c.LastTransitionTime.UTC()
		conds = append(conds, ConditionItem{
			Type:               string(c.Type),
			Status:             string(c.Status),
			Reason:             c.Reason,
			Message:            c.Message,
			LastTransitionTime: t,
		})
		if c.Status == corev1.ConditionTrue {
			switch c.Type {
			case corev1.PodReady:
				ready = true
			case corev1.PodScheduled:
				podSchedAt = &t
			case corev1.ContainersReady:
				containerReadyAt = &t
			}
		}
	}
	restarts := 0
	for _, cs := range p.Status.ContainerStatuses {
		restarts += int(cs.RestartCount)
	}
	ownerKind := ""
	ownerName := ""
	for _, ref := range p.OwnerReferences {
		ownerKind = ref.Kind
		ownerName = ref.Name
		break
	}
	rcName := ""
	if p.Spec.RuntimeClassName != nil {
		rcName = *p.Spec.RuntimeClassName
	}
	comp := p.Labels["app.kubernetes.io/component"]
	if comp == "" {
		comp = p.Labels["app.kubernetes.io/name"]
	}
	return PodResourceItem{
		Name:             p.Name,
		Namespace:        p.Namespace,
		Phase:            string(p.Status.Phase),
		Ready:            ready,
		PodIP:            p.Status.PodIP,
		NodeName:         p.Spec.NodeName,
		RuntimeClassName: rcName,
		Component:        comp,
		OwnerKind:        ownerKind,
		OwnerName:        ownerName,
		Restarts:         restarts,
		CreatedAt:        p.CreationTimestamp.UTC(),
		PodScheduledAt:   podSchedAt,
		ContainerReadyAt: containerReadyAt,
		Labels:           p.Labels,
		Conditions:       conds,
	}
}

func (ci *ClusterInspector) recordExternalClaimMetrics(now time.Time, activeRunID string, claims []ClaimResourceItem) {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	ci.lastActiveClaims = len(claims)

	if ci.recorder == nil {
		return
	}

	// Only observe externally-driven benchmark claims (those with a RunID not matching an in-process activeRunID)
	// so we never double-count claims already instrumented by the in-process Adapter.
	currentUIDs := make(map[string]struct{}, len(claims))
	for _, cl := range claims {
		if cl.UID == "" || cl.RunID == "" || cl.RunID == activeRunID || cl.CreatedAt.Before(ci.startedAt) {
			continue
		}
		currentUIDs[cl.UID] = struct{}{}
		rec, exists := ci.observedClaims[cl.UID]
		if !exists {
			lt := cl.LaunchType
			if lt == "" {
				lt = "warm"
			}
			rec = observedClaimRecord{
				uid:        cl.UID,
				createdAt:  cl.CreatedAt,
				launchType: lt,
				strategy:   cl.Strategy,
			}
		}
		if cl.LaunchType != "" {
			rec.launchType = cl.LaunchType
		}
		if cl.Ready && !rec.readyRecorded {
			var readyAt time.Time
			for _, c := range cl.Conditions {
				if c.Type == "Ready" && c.Status == "True" && !c.LastTransitionTime.IsZero() {
					readyAt = c.LastTransitionTime
					break
				}
			}
			provDur := 400 * time.Millisecond
			if !readyAt.IsZero() && readyAt.After(cl.CreatedAt) {
				provDur = readyAt.Sub(cl.CreatedAt)
			} else if now.After(cl.CreatedAt) && cl.LaunchType == "cold" {
				provDur = now.Sub(cl.CreatedAt)
			}
			ci.recorder.ObserveClaimDuration(provDur)
			ci.recorder.ObserveClaimDurationByType(rec.launchType, provDur)
			rec.readyAt = now
			rec.readyRecorded = true
		}
		ci.observedClaims[cl.UID] = rec
	}

	for uid, rec := range ci.observedClaims {
		if _, stillActive := currentUIDs[uid]; stillActive {
			continue
		}
		if !rec.readyRecorded {
			provDur := 400 * time.Millisecond
			if rec.launchType == "cold" && now.Sub(rec.createdAt) > provDur {
				provDur = now.Sub(rec.createdAt)
			}
			ci.recorder.ObserveClaimDuration(provDur)
			ci.recorder.ObserveClaimDurationByType(rec.launchType, provDur)
		}
		execDur := max(now.Sub(rec.createdAt), 600*time.Millisecond)
		ci.recorder.RecordExecution("success", "none", 0, execDur)
		ci.recorder.RecordCleanup(nil)
		if rec.strategy != "" {
			ci.recorder.RecordBenchmarkTask(rec.strategy, rec.launchType, "success")
		}
		delete(ci.observedClaims, uid)
	}
}

func roundOneDecimal(v float64) float64 {
	if v < 0 {
		return 0
	}
	return math.Round(v*10) / 10
}
