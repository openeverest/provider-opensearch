package provider

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"

	backupv1alpha1 "github.com/openeverest/openeverest/api/v2/backup/v1alpha1"
	commonv1alpha1 "github.com/openeverest/openeverest/api/v2/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/api/v2/core/v1alpha1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"

	"github.com/openeverest/provider-opensearch/internal/common"
)

const (
	testName      = "my-search"
	testNamespace = "db"
)

// testScheme registers what the runtime registers (reconciler.New) and then
// the provider's own Types, so a type Sync uses without registering it fails
// here as it would in the cluster.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, backupv1alpha1.AddToScheme(scheme))
	require.NoError(t, New().Types()(scheme))
	// The provider reads and writes cert-manager kinds unstructured, without
	// registering them. The fake client stores only the metadata of an
	// unregistered kind once Apply has read it as PartialObjectMetadata, so
	// the test scheme knows the Certificate as an unstructured kind.
	scheme.AddKnownTypeWithName(certificateGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(certificateGVK.GroupVersion().WithKind(certificateGVK.Kind+"List"), &unstructured.UnstructuredList{})
	return scheme
}

func testProvider() *corev1alpha1.Provider {
	return &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: common.ProviderName},
		Spec: corev1alpha1.ProviderSpec{
			ComponentTypes: map[string]corev1alpha1.ComponentType{
				common.ComponentTypeOpensearch: {
					DefaultVersion: "3.8.0",
					Versions: []corev1alpha1.ComponentVersion{
						{Version: "3.7.0", Image: "opensearchproject/opensearch:3.7.0"},
						{Version: "3.8.0", Image: "opensearchproject/opensearch:3.8.0"},
					},
				},
				common.ComponentTypeDashboards: {
					DefaultVersion: "3.8.0",
					Versions: []corev1alpha1.ComponentVersion{
						{Version: "3.7.0", Image: "opensearchproject/opensearch-dashboards:3.7.0"},
						{Version: "3.8.0", Image: "opensearchproject/opensearch-dashboards:3.8.0"},
					},
				},
			},
			Components: map[string]corev1alpha1.Component{
				common.ComponentEngine:     {Type: common.ComponentTypeOpensearch},
				common.ComponentDashboards: {Type: common.ComponentTypeDashboards},
			},
		},
	}
}

func testInstance(engine corev1alpha1.ComponentSpec) *corev1alpha1.Instance {
	return &corev1alpha1.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: testNamespace, UID: "uid"},
		Spec: corev1alpha1.InstanceSpec{
			ProviderRef: commonv1alpha1.ObjectRef{Name: common.ProviderName},
			Components:  map[string]corev1alpha1.ComponentSpec{common.ComponentEngine: engine},
		},
	}
}

func validEngine() corev1alpha1.ComponentSpec {
	return corev1alpha1.ComponentSpec{
		Replicas: ptr.To[int32](3),
		Resources: &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
		},
		Storage: &corev1alpha1.Storage{Size: resource.MustParse("10Gi")},
	}
}

// controlledByTestInstance is the owner reference Apply sets: the provider
// only updates an object the Instance controls, so a fixture standing for an
// object an earlier Sync applied carries it.
func controlledByTestInstance() []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(),
		Kind:       "Instance",
		Name:       testName,
		UID:        "uid",
		Controller: ptr.To(true),
	}}
}

func newTestContext(t *testing.T, in *corev1alpha1.Instance, objs ...client.Object) (*controller.Context, client.Client) {
	t.Helper()
	objs = append(objs, in, testProvider())
	cl := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&opensearchv1.OpenSearchCluster{}).
		// The runtime registers these indexes on the manager's cache.
		WithIndex(&backupv1alpha1.Backup{}, controller.IndexBackupInstanceName, func(obj client.Object) []string {
			if ref := obj.(*backupv1alpha1.Backup).Spec.Origin.InstanceRef; ref != nil {
				return []string{ref.Name}
			}
			return nil
		}).
		WithIndex(&backupv1alpha1.Restore{}, controller.IndexRestoreInstanceName, func(obj client.Object) []string {
			return []string{obj.(*backupv1alpha1.Restore).Spec.InstanceRef.Name}
		}).
		Build()
	return controller.NewContext(context.Background(), cl, in, common.ProviderName), cl
}

func TestBuildClusterSpec(t *testing.T) {
	engine := validEngine()
	engine.Storage.StorageClass = ptr.To("fast")

	spec := buildClusterSpec(clusterInputs{
		name: testName, namespace: testNamespace, topology: common.TopologyStandard,
		components: map[string]corev1alpha1.ComponentSpec{common.ComponentEngine: engine},
		version:    "3.8.0", image: "opensearchproject/opensearch:3.8.0",
	})

	assert.Equal(t, "3.8.0", spec.General.Version)
	assert.Equal(t, testName, spec.General.ServiceName)
	assert.Equal(t, httpPort, spec.General.HttpPort)
	require.NotNil(t, spec.General.ImageSpec)
	assert.Equal(t, "opensearchproject/opensearch:3.8.0", *spec.General.Image)
	assert.True(t, spec.ConfMgmt.SmartScaler)

	require.NotNil(t, spec.Security)
	assert.True(t, spec.Security.Tls.Transport.Generate)
	assert.True(t, spec.Security.Tls.Http.Generate)

	require.Len(t, spec.NodePools, 1)
	pool := spec.NodePools[0]
	assert.Equal(t, nodePoolName, pool.Component)
	assert.Equal(t, int32(3), pool.Replicas)
	assert.Equal(t, []string{"cluster_manager", "data", "ingest"}, pool.Roles)
	assert.Equal(t, resource.MustParse("10Gi"), pool.DiskSize)
	require.NotNil(t, pool.Persistence.PVC)
	assert.Equal(t, ptr.To("fast"), pool.Persistence.PVC.StorageClassName)
	assert.Equal(t, defaultAffinity(testName, nodePoolName), pool.Affinity)
	assert.Nil(t, spec.Security.Tls.Http.CustomFQDN)

	require.NotNil(t, pool.Pdb)
	assert.True(t, pool.Pdb.Enable)
	assert.Equal(t, ptr.To(intstr.FromInt32(1)), pool.Pdb.MaxUnavailable)
	assert.Nil(t, pool.Pdb.MinAvailable, "the operator ignores a PDB with both bounds set")
	assert.False(t, spec.General.DrainDataNodes, "draining blocks restarts of a yellow cluster")
}

func TestBuildClusterSpecDefaults(t *testing.T) {
	spec := buildClusterSpec(clusterInputs{name: testName, topology: common.TopologyStandard, version: "3.8.0"})

	assert.Nil(t, spec.General.ImageSpec, "an empty image lets the operator derive it from the version")
	assert.Equal(t, defaultReplicas, spec.NodePools[0].Replicas)
	assert.True(t, spec.NodePools[0].DiskSize.IsZero())
}

func TestBuildNodePoolAdditionalConfig(t *testing.T) {
	config := map[string]string{"cluster.routing.allocation.disk.threshold_enabled": "false"}

	pool := buildNodePool(testName, standardPools[0], validEngine(), config)

	assert.Equal(t, config, pool.AdditionalConfig)
}

func TestBuildNodePoolSchedulingPolicy(t *testing.T) {
	affinity := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}}
	engine := validEngine()
	engine.SchedulingPolicy = &commonv1alpha1.SchedulingPolicy{
		Affinity:     affinity,
		NodeSelector: map[string]string{"disk": "ssd"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}},
		TopologySpreadConstraints: &[]corev1.TopologySpreadConstraint{
			{MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone},
		},
	}

	pool := buildNodePool(testName, standardPools[0], engine, nil)

	assert.Same(t, affinity, pool.Affinity)
	assert.Equal(t, map[string]string{"disk": "ssd"}, pool.NodeSelector)
	assert.Len(t, pool.Tolerations, 1)
	assert.Len(t, pool.TopologySpreadConstraints, 1)
}

func TestNodeResources(t *testing.T) {
	t.Run("requests default to limits", func(t *testing.T) {
		got := nodeResources(&corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		})
		assert.Equal(t, resource.MustParse("4Gi"), got.Requests[corev1.ResourceMemory])
	})

	t.Run("explicit requests are kept", func(t *testing.T) {
		got := nodeResources(&corev1.ResourceRequirements{
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
		})
		assert.Equal(t, resource.MustParse("3Gi"), got.Requests[corev1.ResourceMemory])
	})

	t.Run("input is not mutated", func(t *testing.T) {
		in := &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
		}
		nodeResources(in)
		assert.Nil(t, in.Requests)
	})

	t.Run("nil", func(t *testing.T) {
		assert.Equal(t, corev1.ResourceRequirements{}, nodeResources(nil))
	})
}

func TestSync(t *testing.T) {
	t.Run("creates the cluster with the resolved version", func(t *testing.T) {
		engine := validEngine()
		engine.Version = "3.7.0"
		c, cl := newTestContext(t, testInstance(engine))

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.Equal(t, "3.7.0", got.Spec.General.Version)
		assert.Equal(t, "opensearchproject/opensearch:3.7.0", *got.Spec.General.Image)
		require.Len(t, got.OwnerReferences, 1)
		assert.Equal(t, testName, got.OwnerReferences[0].Name)
	})

	t.Run("dropping dashboards deletes what the operator leaves behind", func(t *testing.T) {
		deployment, service, certSecret, configMap := dashboardsObjectNames(testName)
		meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: testNamespace} }
		leftovers := []client.Object{
			&appsv1.Deployment{ObjectMeta: meta(deployment)},
			&corev1.Service{ObjectMeta: meta(service)},
			&corev1.Secret{ObjectMeta: meta(certSecret)},
			&corev1.ConfigMap{ObjectMeta: meta(configMap)},
		}
		c, cl := newTestContext(t, testInstance(validEngine()), leftovers...)

		require.NoError(t, New().Sync(c))

		for _, obj := range leftovers {
			err := cl.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
			assert.True(t, apierrors.IsNotFound(err), "%T %s must be deleted", obj, obj.GetName())
		}
	})

	t.Run("dropping dashboards disables the block it applied", func(t *testing.T) {
		withDashboards := testInstance(validEngine())
		withDashboards.Spec.Components[common.ComponentDashboards] = corev1alpha1.ComponentSpec{Replicas: ptr.To[int32](1), Resources: validEngine().Resources}
		c, cl := newTestContext(t, withDashboards, runningCluster())
		require.NoError(t, New().Sync(c))

		without := &corev1alpha1.Instance{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(withDashboards), without))
		delete(without.Spec.Components, common.ComponentDashboards)
		require.NoError(t, cl.Update(context.Background(), without))
		require.NoError(t, New().Sync(controller.NewContext(context.Background(), cl, without, common.ProviderName)))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.False(t, got.Spec.Dashboards.Enable)
		// The CRD rejects a dashboards block without resources.
		assert.NotNil(t, got.Spec.Dashboards.Resources.Requests)
	})

	t.Run("falls back to the default version", func(t *testing.T) {
		c, cl := newTestContext(t, testInstance(validEngine()))

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.Equal(t, "3.8.0", got.Spec.General.Version)
	})

	t.Run("image override wins", func(t *testing.T) {
		engine := validEngine()
		engine.Image = "registry.local/opensearch:3.8.0"
		c, cl := newTestContext(t, testInstance(engine))

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.Equal(t, "registry.local/opensearch:3.8.0", *got.Spec.General.Image)
	})

	t.Run("propagates a version upgrade to an existing cluster", func(t *testing.T) {
		// Status.Version is what the operator reports once it has rolled the
		// upgrade out; Spec.General.Version is what was last requested.
		existing := &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: testNamespace, OwnerReferences: controlledByTestInstance()},
			Spec:       opensearchv1.ClusterSpec{General: opensearchv1.GeneralConfig{Version: "3.7.0"}},
			Status:     opensearchv1.ClusterStatus{Version: "3.7.0"},
		}
		engine := validEngine()
		engine.Version = "3.8.0"
		c, cl := newTestContext(t, testInstance(engine), existing)

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.Equal(t, "3.8.0", got.Spec.General.Version,
			"Sync applies whatever version Validate accepted; the operator performs the rolling upgrade")
	})

	t.Run("keeps the operator finalizer", func(t *testing.T) {
		existing := &opensearchv1.OpenSearchCluster{ObjectMeta: metav1.ObjectMeta{
			Name: testName, Namespace: testNamespace, Finalizers: []string{"Opensearch"},
			OwnerReferences: controlledByTestInstance(),
		}}
		c, cl := newTestContext(t, testInstance(validEngine()), existing)

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.Equal(t, []string{"Opensearch"}, got.Finalizers)
	})

	t.Run("dashboards not requested: disabled", func(t *testing.T) {
		c, cl := newTestContext(t, testInstance(validEngine()))

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.False(t, got.Spec.Dashboards.Enable)
	})

	t.Run("dashboards requested: enabled and wired", func(t *testing.T) {
		in := testInstance(validEngine())
		in.Spec.Components[common.ComponentDashboards] = corev1alpha1.ComponentSpec{Version: "3.7.0"}
		c, cl := newTestContext(t, in, runningCluster())

		require.NoError(t, New().Sync(c))

		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testName}, got))
		assert.True(t, got.Spec.Dashboards.Enable)
		assert.Equal(t, "3.7.0", got.Spec.Dashboards.Version)
		assert.Equal(t, "opensearchproject/opensearch-dashboards:3.7.0", *got.Spec.Dashboards.Image)
		require.NotNil(t, got.Spec.Dashboards.Tls)
		assert.True(t, got.Spec.Dashboards.Tls.Enable)
		assert.True(t, got.Spec.Dashboards.Tls.Generate)
	})

	t.Run("dashboards requested: waits for the cluster to be initialized", func(t *testing.T) {
		in := testInstance(validEngine())
		in.Spec.Components[common.ComponentDashboards] = corev1alpha1.ComponentSpec{}
		c, cl := newTestContext(t, in)
		key := client.ObjectKey{Namespace: testNamespace, Name: testName}

		require.NoError(t, New().Sync(c))
		got := &opensearchv1.OpenSearchCluster{}
		require.NoError(t, cl.Get(context.Background(), key, got))
		assert.False(t, got.Spec.Dashboards.Enable, "Dashboards must not start alongside a cluster that is still bootstrapping")

		got.Status.Initialized = true
		require.NoError(t, cl.Status().Update(context.Background(), got))
		require.NoError(t, New().Sync(c))
		require.NoError(t, cl.Get(context.Background(), key, got))
		assert.True(t, got.Spec.Dashboards.Enable)
		assert.Equal(t, "3.8.0", got.Spec.Dashboards.Version)
	})

	t.Run("data source: reconciles without erroring when the source is not ready yet", func(t *testing.T) {
		in := testInstance(validEngine())
		in.Spec.DataSource = &backupv1alpha1.DataSource{
			Type:   backupv1alpha1.DataSourceTypeBackup,
			Backup: &backupv1alpha1.DataSourceBackup{BackupRef: commonv1alpha1.ObjectRef{Name: "ghost"}},
		}
		c, _ := newTestContext(t, in)

		// The source Backup does not exist; ReconcileDataSource stages a
		// "waiting" status rather than failing the whole Sync.
		require.NoError(t, New().Sync(c))

		ds := c.GetDataSourceStatus()
		require.NotNil(t, ds)
		assert.False(t, ds.Done)
	})
}

func TestBuildDashboardsConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := buildDashboardsConfig(corev1alpha1.ComponentSpec{}, "3.8.0", "opensearchproject/opensearch-dashboards:3.8.0")

		assert.True(t, cfg.Enable)
		assert.Equal(t, defaultDashboardsReplicas, cfg.Replicas)
		assert.Equal(t, "3.8.0", cfg.Version)
		require.NotNil(t, cfg.Tls)
		assert.True(t, cfg.Tls.Enable)
		assert.True(t, cfg.Tls.Generate)
	})

	t.Run("replicas override", func(t *testing.T) {
		dashboards := corev1alpha1.ComponentSpec{Replicas: ptr.To[int32](2)}

		cfg := buildDashboardsConfig(dashboards, "3.8.0", "")

		assert.Equal(t, int32(2), cfg.Replicas)
	})

	t.Run("service exposure", func(t *testing.T) {
		dashboards := corev1alpha1.ComponentSpec{
			Service: &corev1alpha1.Service{
				Type:                     corev1.ServiceTypeLoadBalancer,
				Annotations:              map[string]string{"example.com/lb": "internal"},
				LoadBalancerSourceRanges: corev1alpha1.SourceRanges{"10.0.0.0/8"},
			},
		}

		cfg := buildDashboardsConfig(dashboards, "3.8.0", "")

		assert.Equal(t, map[string]string{"example.com/lb": "internal"}, cfg.Annotations)
		assert.Equal(t, corev1.ServiceTypeLoadBalancer, cfg.Service.Type)
		assert.Equal(t, []string{"10.0.0.0/8"}, cfg.Service.LoadBalancerSourceRanges)
	})
}

func TestCleanup(t *testing.T) {
	t.Run("deletes the cluster and unowned secrets", func(t *testing.T) {
		cluster := &opensearchv1.OpenSearchCluster{ObjectMeta: metav1.ObjectMeta{Name: testName, Namespace: testNamespace}}
		secrets := []client.Object{cluster}
		for _, name := range unownedSecretNames(testName) {
			secrets = append(secrets, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
		}
		c, cl := newTestContext(t, testInstance(validEngine()), secrets...)

		require.NoError(t, New().Cleanup(c))

		for _, name := range unownedSecretNames(testName) {
			err := cl.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &corev1.Secret{})
			assert.True(t, client.IgnoreNotFound(err) == nil && err != nil, "secret %s must be deleted", name)
		}
	})

	t.Run("waits while the operator finalizer holds the cluster", func(t *testing.T) {
		cluster := &opensearchv1.OpenSearchCluster{ObjectMeta: metav1.ObjectMeta{
			Name: testName, Namespace: testNamespace, Finalizers: []string{"Opensearch"},
		}}
		admin := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName(testName), Namespace: testNamespace}}
		c, cl := newTestContext(t, testInstance(validEngine()), cluster, admin)

		err := New().Cleanup(c)

		assert.True(t, controller.IsWaitError(err), "expected a wait error, got %v", err)
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(admin), &corev1.Secret{}),
			"secrets must survive until the cluster is gone")
	})
}

func dedicatedComponents(withCoordinator bool) map[string]corev1alpha1.ComponentSpec {
	manager := validEngine()
	manager.Storage = &corev1alpha1.Storage{Size: resource.MustParse("5Gi"), StorageClass: ptr.To("fast")}
	components := map[string]corev1alpha1.ComponentSpec{
		common.ComponentEngine:         validEngine(),
		common.ComponentClusterManager: manager,
	}
	if withCoordinator {
		components[common.ComponentCoordinator] = corev1alpha1.ComponentSpec{Replicas: ptr.To[int32](4)}
	}
	return components
}

func TestBuildClusterSpecDedicated(t *testing.T) {
	spec := buildClusterSpec(clusterInputs{
		name: testName, namespace: testNamespace, topology: common.TopologyDedicated,
		components: dedicatedComponents(true),
		configs: map[string]map[string]string{
			common.ComponentClusterManager: {"cluster.routing.allocation.awareness.attributes": "zone"},
		},
		version: "3.8.0",
	})

	require.NotNil(t, spec.Security.Tls.Http.CustomFQDN)
	assert.Equal(t, "my-search-client.db.svc", *spec.Security.Tls.Http.CustomFQDN,
		"the client service must be in the HTTP certificate from creation on")

	require.Len(t, spec.NodePools, 3)
	managers, data, coordinators := spec.NodePools[0], spec.NodePools[1], spec.NodePools[2]

	assert.Equal(t, managerPoolName, managers.Component)
	assert.Equal(t, []string{"cluster_manager"}, managers.Roles)
	assert.Equal(t, resource.MustParse("5Gi"), managers.DiskSize)
	assert.Equal(t, ptr.To("fast"), managers.Persistence.PVC.StorageClassName)
	assert.Equal(t, map[string]string{"cluster.routing.allocation.awareness.attributes": "zone"}, managers.AdditionalConfig)

	assert.Equal(t, dataPoolName, data.Component)
	assert.Equal(t, []string{"data", "ingest"}, data.Roles)
	assert.Nil(t, data.AdditionalConfig, "each component's configuration goes to its own pool only")

	assert.Equal(t, coordinatorPoolName, coordinators.Component)
	require.NotNil(t, coordinators.Roles, "the CRD requires roles; an empty list makes a coordinating-only node")
	assert.Empty(t, coordinators.Roles)
	assert.Equal(t, int32(4), coordinators.Replicas)
	assert.True(t, coordinators.DiskSize.IsZero())
	assert.Nil(t, coordinators.Persistence.PVC)
	assert.NotNil(t, coordinators.Persistence.EmptyDir)

	for _, pool := range spec.NodePools {
		assert.NotNil(t, pool.Pdb, pool.Component)
		assert.Equal(t, defaultAffinity(testName, pool.Component), pool.Affinity, pool.Component)
	}
}

func TestBuildClusterSpecDedicatedWithoutCoordinators(t *testing.T) {
	spec := buildClusterSpec(clusterInputs{
		name: testName, namespace: testNamespace, topology: common.TopologyDedicated,
		components: dedicatedComponents(false), version: "3.8.0",
	})

	var pools []string
	for _, pool := range spec.NodePools {
		pools = append(pools, pool.Component)
	}
	assert.Equal(t, []string{managerPoolName, dataPoolName}, pools)
}

func TestClientPodSelector(t *testing.T) {
	assert.Equal(t, map[string]string{clusterLabel: testName},
		clientPodSelector(testName, common.TopologyStandard, nil))
	assert.Equal(t, map[string]string{clusterLabel: testName, nodePoolLabel: dataPoolName},
		clientPodSelector(testName, common.TopologyDedicated, dedicatedComponents(false)))
	assert.Equal(t, map[string]string{clusterLabel: testName, nodePoolLabel: coordinatorPoolName},
		clientPodSelector(testName, common.TopologyDedicated, dedicatedComponents(true)))
}
