/*
Copyright 2021.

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

package controllers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	uns "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrl_builder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"

	sriovnetworkv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/apply"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/consts"
	snolog "github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/log"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/render"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/status"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/utils"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/vars"
)

// SriovOperatorConfigReconciler reconciles a SriovOperatorConfig object
type SriovOperatorConfigReconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	StatusPatcher status.Interface
	// Test-only hooks let direct reconciler tests inject manifest operations
	// without mutating shared package-level helpers.
	renderManifestFn renderManifestFunc
	applyManifestFn  applyManifestFunc
	deleteManifestFn applyManifestFunc
}

// renderManifests renders operator manifests using a reconciler-scoped renderer
// when one is configured for tests.
func (r *SriovOperatorConfigReconciler) renderManifests(path string, data *render.RenderData) ([]*uns.Unstructured, error) {
	if r.renderManifestFn != nil {
		return r.renderManifestFn(path, data)
	}

	return render.RenderDir(path, data)
}

// applyManifest applies a rendered object using a reconciler-scoped applier
// when one is configured for tests.
func (r *SriovOperatorConfigReconciler) applyManifest(ctx context.Context, c client.Client, obj *uns.Unstructured) error {
	if r.applyManifestFn != nil {
		return r.applyManifestFn(ctx, c, obj)
	}

	return apply.ApplyObject(ctx, c, obj)
}

// deleteManifest deletes a rendered object using a reconciler-scoped deleter
// when one is configured for tests.
func (r *SriovOperatorConfigReconciler) deleteManifest(ctx context.Context, c client.Client, obj *uns.Unstructured) error {
	if r.deleteManifestFn != nil {
		return r.deleteManifestFn(ctx, c, obj)
	}

	return apply.DeleteObject(ctx, c, obj)
}

// getTLSTemplateData retrieves TLS configuration data for manifest rendering.
// It first reads the TLS_CIPHER_SUITES and TLS_MIN_VERSION environment variables
// and validates them (converting cipher names to IANA format, filtering insecure ciphers,
// and enforcing TLS 1.2 minimum).
// Empty strings are returned when no configuration is set, which means components use their defaults.
func (r *SriovOperatorConfigReconciler) getTLSTemplateData() (map[string]string, error) {
	logger := log.Log.WithName("getTLSTemplateData")

	result := map[string]string{
		"TLSCipherSuites":     "",
		"TLSMinVersion":       "",
		"TLSCurvePreferences": "",
	}

	envCiphers := os.Getenv("TLS_CIPHER_SUITES")
	envMinVersion := os.Getenv("TLS_MIN_VERSION")
	envCurvePreferences := os.Getenv("TLS_CURVE_PREFERENCES")

	if envCiphers != "" || envMinVersion != "" || envCurvePreferences != "" {
		envTLSConfig, err := utils.BuildTLSConfig(envCiphers, envMinVersion, envCurvePreferences)
		if err != nil {
			return nil, fmt.Errorf("invalid TLS environment variables: %w", err)
		}
		if envTLSConfig != nil {
			result["TLSCipherSuites"] = envTLSConfig.CipherSuites
			result["TLSMinVersion"] = envTLSConfig.MinTLSVersion
			result["TLSCurvePreferences"] = envTLSConfig.CurvePreferences
		}
	}

	if result["TLSCurvePreferences"] != "" {
		numericIDs, err := utils.CurveNamesToIDs(result["TLSCurvePreferences"])
		if err != nil {
			return nil, fmt.Errorf("failed to convert curve preference names to IDs: %w", err)
		}
		result["TLSCurvePreferences"] = numericIDs
	}

	logger.V(2).Info("TLS config",
		"TLSCipherSuites", result["TLSCipherSuites"],
		"TLSMinVersion", result["TLSMinVersion"],
		"TLSCurvePreferences", result["TLSCurvePreferences"])
	return result, nil
}

//+kubebuilder:rbac:groups=sriovnetwork.clastix.io,resources=sriovoperatorconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=sriovnetwork.clastix.io,resources=sriovoperatorconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=sriovnetwork.clastix.io,resources=sriovoperatorconfigs/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the SriovOperatorConfig object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (r *SriovOperatorConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx).WithValues("sriovoperatorconfig", req.NamespacedName)
	logger.Info("Reconciling SriovOperatorConfig")

	// Note: in SetupWithManager we setup manager to enqueue only default config obj
	defaultConfig := &sriovnetworkv1.SriovOperatorConfig{}
	err = r.Get(ctx, req.NamespacedName, defaultConfig)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("default SriovOperatorConfig object not found. waiting for creation.")
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		logger.Error(err, "Failed to get default SriovOperatorConfig object")
		return reconcile.Result{}, err
	}

	snolog.SetLogLevel(defaultConfig.Spec.LogLevel)

	defer func() {
		conditionErr := r.applyReadyCondition(ctx, defaultConfig, err)
		if conditionErr == nil {
			return
		}

		logger.Error(conditionErr, "Failed to apply Ready condition")
		err = errors.Join(err, conditionErr)
	}()

	// examine DeletionTimestamp to determine if object is under deletion
	if !defaultConfig.ObjectMeta.DeletionTimestamp.IsZero() {
		// The object is being deleted
		return r.handleSriovOperatorConfigDeletion(ctx, defaultConfig, logger)
	}

	if err = r.syncOperatorConfigFinalizers(ctx, defaultConfig, logger); err != nil {
		return reconcile.Result{}, err
	}

	if vars.FeatureGate.Set(defaultConfig.Spec.FeatureGates) {
		logger.Info("Updated featureGates", "featureGates", vars.FeatureGate.String())
	}

	if !defaultConfig.Spec.EnableInjector {
		logger.Info("SR-IOV Network Resource Injector is disabled.")
	}

	if !defaultConfig.Spec.EnableOperatorWebhook {
		logger.Info("SR-IOV Network Operator Webhook is disabled.")
	}

	// Render and sync webhook objects
	if err = r.syncWebhookObjs(ctx, defaultConfig); err != nil {
		return reconcile.Result{}, err
	}

	// Sync SriovNetworkConfigDaemon objects
	if err = r.syncConfigDaemonSet(ctx, defaultConfig); err != nil {
		return reconcile.Result{}, err
	}

	if err = r.syncResourceProvider(ctx, defaultConfig); err != nil {
		return reconcile.Result{}, err
	}

	if err = r.syncMetricsExporter(ctx, defaultConfig); err != nil {
		return reconcile.Result{}, err
	}

	logger.Info("Reconcile SriovOperatorConfig completed successfully")
	return reconcile.Result{RequeueAfter: consts.ResyncPeriod}, nil
}

// applyReadyCondition updates the shared Ready condition for SriovOperatorConfig
// using the shared SSA status patcher.
func (r *SriovOperatorConfigReconciler) applyReadyCondition(ctx context.Context, config *sriovnetworkv1.SriovOperatorConfig, reconcileErr error) error {
	conditionStatus := metav1.ConditionTrue
	reason := sriovnetworkv1.ReasonOperatorConfigReady
	message := "SriovOperatorConfig reconciled successfully"

	if reconcileErr != nil {
		conditionStatus = metav1.ConditionFalse
		message = reconcileErr.Error()
		reason = sriovnetworkv1.ReasonOperatorConfigSyncFailed
	}

	err := r.StatusPatcher.ApplyCondition(ctx, config,
		status.NewCondition(sriovnetworkv1.ConditionReady, conditionStatus, reason, message, config.GetGeneration()))
	if apierrors.IsNotFound(err) {
		return nil
	}

	return err
}

// defaultConfigPredicate creates a predicate.Predicate that will return true
// only for the default sriovoperatorconfig obj.
func defaultConfigPredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(object client.Object) bool {
		if object.GetName() == consts.DefaultConfigName && object.GetNamespace() == vars.Namespace {
			return true
		}
		return false
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *SriovOperatorConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sriovnetworkv1.SriovOperatorConfig{}, ctrl_builder.WithPredicates(defaultConfigPredicate())).
		Owns(&appsv1.DaemonSet{}).
		Owns(&corev1.ConfigMap{}).
		Complete(r)
}

func (r *SriovOperatorConfigReconciler) syncConfigDaemonSet(ctx context.Context, dc *sriovnetworkv1.SriovOperatorConfig) error {
	logger := log.Log.WithName("syncConfigDaemonset")
	logger.V(1).Info("Start to sync config daemonset")

	data := render.MakeRenderData()
	data.Data["Image"] = os.Getenv("SRIOV_NETWORK_CONFIG_DAEMON_IMAGE")
	data.Data["Namespace"] = vars.Namespace
	data.Data["SRIOVCNIImage"] = os.Getenv("SRIOV_CNI_IMAGE")
	data.Data["SRIOVInfiniBandCNIImage"] = os.Getenv("SRIOV_INFINIBAND_CNI_IMAGE")
	data.Data["OVSCNIImage"] = os.Getenv("OVS_CNI_IMAGE")
	data.Data["RDMACNIImage"] = os.Getenv("RDMA_CNI_IMAGE")
	data.Data["DevMode"] = os.Getenv("DEV_MODE")
	data.Data["UseExternalDrainer"] = vars.UseExternalDrainer
	data.Data["ImagePullSecrets"] = GetImagePullSecrets()
	if dc.Spec.ConfigurationMode == sriovnetworkv1.SystemdConfigurationMode {
		data.Data["UsedSystemdMode"] = true
	} else {
		data.Data["UsedSystemdMode"] = false
	}
	data.Data["ParallelNicConfig"] = vars.FeatureGate.IsEnabled(consts.ParallelNicConfigFeatureGate)
	data.Data["ManageSoftwareBridges"] = vars.FeatureGate.IsEnabled(consts.ManageSoftwareBridgesFeatureGate)

	data.Data["CNIBinPath"] = GetCNIBinPath()

	if len(dc.Spec.DisablePlugins) > 0 {
		logger.V(1).Info("DisablePlugins provided", "DisablePlugins", dc.Spec.DisablePlugins)
		data.Data["DisablePlugins"] = strings.Join(dc.Spec.DisablePlugins.ToStringSlice(), ",")
	}

	data.Data["ConfigDaemonEnvVars"] = dc.Spec.ConfigDaemonEnvVars

	objs, err := r.renderManifests(consts.ConfigDaemonPath, &data)
	if err != nil {
		logger.Error(err, "Fail to render config daemon manifests")
		return err
	}
	// Sync DaemonSets
	for _, obj := range objs {
		if obj.GetKind() == consts.DaemonSet {
			err = updateDaemonsetNodeSelector(obj, dc.Spec.ConfigDaemonNodeSelector)
			if err != nil {
				return err
			}
		}

		err = r.syncK8sResource(ctx, dc, obj)
		if err != nil {
			logger.Error(err, "Couldn't sync SR-IOV daemons objects")
			return err
		}
	}
	return nil
}

// syncResourceProvider deploys the selected provider, then removes the other one.
// Users must wait for rollout and removal to finish before creating node policies.
// The device-plugin ConfigMap is retained for reuse when returning to that mode.
func (r *SriovOperatorConfigReconciler) syncResourceProvider(ctx context.Context, config *sriovnetworkv1.SriovOperatorConfig) error {
	if vars.FeatureGate.IsEnabled(consts.DynamicResourceAllocationFeatureGate) {
		if err := syncDRADriverObjs(ctx, r.Client, r.Scheme, config, r.renderManifests, r.applyManifest); err != nil {
			return fmt.Errorf("failed to sync DRA driver: %w", err)
		}
		return cleanupDevicePluginObjs(ctx, r.Client, config, vars.FeatureGate, r.renderManifests)
	}
	if err := syncPluginDaemonObjs(ctx, r.Client, r.Scheme, config, vars.FeatureGate, r.renderManifests, r.applyManifest); err != nil {
		return fmt.Errorf("failed to sync device plugin: %w", err)
	}
	return cleanupDRADriverObjs(ctx, r.Client, config, r.renderManifests)
}

func (r *SriovOperatorConfigReconciler) syncMetricsExporter(ctx context.Context, dc *sriovnetworkv1.SriovOperatorConfig) error {
	logger := log.Log.WithName("syncMetricsExporter")
	logger.V(1).Info("Start to sync metrics exporter")
	tlsData, err := r.getTLSTemplateData()
	if err != nil {
		return err
	}

	data := render.MakeRenderData()
	data.Data["Image"] = os.Getenv("METRICS_EXPORTER_IMAGE")
	data.Data["Namespace"] = vars.Namespace
	data.Data["ImagePullSecrets"] = GetImagePullSecrets()
	data.Data["MetricsExporterSecretName"] = os.Getenv("METRICS_EXPORTER_SECRET_NAME")
	data.Data["MetricsExporterPort"] = os.Getenv("METRICS_EXPORTER_PORT")
	data.Data["MetricsExporterKubeRbacProxyImage"] = os.Getenv("METRICS_EXPORTER_KUBE_RBAC_PROXY_IMAGE")
	data.Data["MetricsExporterSELinuxType"] = os.Getenv("METRICS_EXPORTER_SELINUX_TYPE")

	data.Data["IsPrometheusOperatorInstalled"] = strings.ToLower(os.Getenv("METRICS_EXPORTER_PROMETHEUS_OPERATOR_ENABLED")) == trueString
	data.Data["PrometheusOperatorDeployRules"] = strings.ToLower(os.Getenv("METRICS_EXPORTER_PROMETHEUS_DEPLOY_RULES")) == trueString
	data.Data["PrometheusOperatorServiceAccount"] = os.Getenv("METRICS_EXPORTER_PROMETHEUS_OPERATOR_SERVICE_ACCOUNT")
	data.Data["PrometheusOperatorNamespace"] = os.Getenv("METRICS_EXPORTER_PROMETHEUS_OPERATOR_NAMESPACE")
	data.Data["TLSCipherSuites"] = tlsData["TLSCipherSuites"]
	data.Data["TLSMinVersion"] = tlsData["TLSMinVersion"]
	data.Data["TLSCurvePreferences"] = tlsData["TLSCurvePreferences"]

	data.Data["NodeSelectorField"] = GetDefaultNodeSelector()
	if dc.Spec.ConfigDaemonNodeSelector != nil {
		data.Data["NodeSelectorField"] = dc.Spec.ConfigDaemonNodeSelector
	}

	objs, err := r.renderManifests(consts.MetricsExporterPath, &data)
	if err != nil {
		logger.Error(err, "Fail to render metrics exporter manifests")
		return err
	}

	if vars.FeatureGate.IsEnabled(consts.MetricsExporterFeatureGate) {
		for _, obj := range objs {
			err = r.syncK8sResource(ctx, dc, obj)
			if err != nil {
				logger.Error(err, "Couldn't sync metrics exporter objects")
				return err
			}
		}

		return nil
	}

	err = r.deleteK8sResources(ctx, objs)
	if err != nil {
		return err
	}

	return nil
}

func (r *SriovOperatorConfigReconciler) syncWebhookObjs(ctx context.Context, dc *sriovnetworkv1.SriovOperatorConfig) error {
	logger := log.Log.WithName("syncWebhookObjs")
	logger.V(1).Info("Start to sync webhook objects")

	// Get TLS configuration data
	tlsData, err := r.getTLSTemplateData()
	if err != nil {
		return err
	}

	for name, path := range webhooks {
		// Render Webhook manifests
		data := render.MakeRenderData()
		data.Data["Namespace"] = vars.Namespace
		data.Data["SRIOVMutatingWebhookName"] = name
		data.Data["NetworkResourcesInjectorImage"] = os.Getenv("NETWORK_RESOURCES_INJECTOR_IMAGE")
		data.Data["SriovNetworkWebhookImage"] = os.Getenv("SRIOV_NETWORK_WEBHOOK_IMAGE")
		data.Data["DevMode"] = os.Getenv("DEV_MODE")
		data.Data["ImagePullSecrets"] = GetImagePullSecrets()
		data.Data["CertManagerEnabled"] = strings.ToLower(os.Getenv("ADMISSION_CONTROLLERS_CERTIFICATES_CERT_MANAGER_ENABLED")) == trueString
		data.Data["OperatorWebhookSecretName"] = os.Getenv("ADMISSION_CONTROLLERS_CERTIFICATES_OPERATOR_SECRET_NAME")
		data.Data["OperatorWebhookCA"] = os.Getenv("ADMISSION_CONTROLLERS_CERTIFICATES_OPERATOR_CA_CRT")
		data.Data["InjectorWebhookSecretName"] = os.Getenv("ADMISSION_CONTROLLERS_CERTIFICATES_INJECTOR_SECRET_NAME")
		data.Data["InjectorWebhookCA"] = os.Getenv("ADMISSION_CONTROLLERS_CERTIFICATES_INJECTOR_CA_CRT")

		operatorWebhookPort := os.Getenv("OPERATOR_WEBHOOK_NETWORK_POLICY_PORT")
		if operatorWebhookPort == "" {
			operatorWebhookPort = "6443"
		}
		data.Data["OperatorWebhookNetworkPolicyPort"] = operatorWebhookPort

		injectorWebhookPort := os.Getenv("INJECTOR_WEBHOOK_NETWORK_POLICY_PORT")
		if injectorWebhookPort == "" {
			injectorWebhookPort = "6443"
		}
		data.Data["InjectorWebhookNetworkPolicyPort"] = injectorWebhookPort

		// check for ResourceInjectorMatchConditionFeatureGate feature gate
		data.Data[consts.ResourceInjectorMatchConditionFeatureGate] = vars.FeatureGate.IsEnabled(consts.ResourceInjectorMatchConditionFeatureGate)

		// TLS configuration data
		data.Data["TLSCipherSuites"] = tlsData["TLSCipherSuites"]
		data.Data["TLSMinVersion"] = tlsData["TLSMinVersion"]
		data.Data["TLSCurvePreferences"] = tlsData["TLSCurvePreferences"]

		objs, err := r.renderManifests(path, &data)
		if err != nil {
			logger.Error(err, "Fail to render webhook manifests")
			return err
		}

		// Delete injector webhook
		if !dc.Spec.EnableInjector && path == consts.InjectorWebHookPath {
			for _, obj := range objs {
				err = r.deleteWebhookObject(ctx, obj)
				if err != nil {
					return err
				}
			}
			logger.Info("SR-IOV Admission Controller is disabled.")
			logger.Info("To enable SR-IOV Admission Controller,")
			logger.Info("Set 'SriovOperatorConfig.Spec.EnableInjector' to true(bool).")
			continue
		}
		// Delete operator webhook
		if !dc.Spec.EnableOperatorWebhook && path == consts.OperatorWebHookPath {
			for _, obj := range objs {
				err = r.deleteWebhookObject(ctx, obj)
				if err != nil {
					return err
				}
			}
			logger.Info("Operator Admission Controller is disabled.")
			logger.Info("To enable Operator Admission Controller,")
			logger.Info("Set 'SriovOperatorConfig.Spec.EnableOperatorWebhook' to true(bool).")
			continue
		}

		// Sync Webhook
		for _, obj := range objs {
			err = r.syncK8sResource(ctx, dc, obj)
			if err != nil {
				logger.Error(err, "Couldn't sync webhook objects")
				return err
			}
		}
	}

	return nil
}

func (r *SriovOperatorConfigReconciler) deleteWebhookObject(ctx context.Context, obj *uns.Unstructured) error {
	if err := r.deleteK8sResource(ctx, obj); err != nil {
		return err
	}
	return nil
}

func (r *SriovOperatorConfigReconciler) deleteK8sResource(ctx context.Context, in *uns.Unstructured) error {
	if err := r.deleteManifest(ctx, r.Client, in); err != nil {
		return fmt.Errorf("failed to delete object %v with err: %v", in, err)
	}
	return nil
}

func (r *SriovOperatorConfigReconciler) deleteK8sResources(ctx context.Context, objs []*uns.Unstructured) error {
	for _, obj := range objs {
		err := r.deleteK8sResource(ctx, obj)
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *SriovOperatorConfigReconciler) syncK8sResource(ctx context.Context, cr *sriovnetworkv1.SriovOperatorConfig, in *uns.Unstructured) error {
	switch in.GetKind() {
	case clusterRoleResourceName, clusterRoleBindingResourceName, mutatingWebhookConfigurationCRDName, validatingWebhookConfigurationCRDName:
	default:
		// set owner-reference only for namespaced objects
		if err := controllerutil.SetControllerReference(cr, in, r.Scheme); err != nil {
			return err
		}
	}
	if err := r.applyManifest(ctx, r.Client, in); err != nil {
		return fmt.Errorf("failed to apply object %v with err: %v", in, err)
	}
	return nil
}

func (r SriovOperatorConfigReconciler) syncOperatorConfigFinalizers(ctx context.Context, defaultConfig *sriovnetworkv1.SriovOperatorConfig, logger logr.Logger) error {
	if sriovnetworkv1.StringInArray(sriovnetworkv1.OPERATORCONFIGFINALIZERNAME, defaultConfig.ObjectMeta.Finalizers) {
		return nil
	}

	newObj := defaultConfig.DeepCopyObject().(client.Object)
	newObj.SetFinalizers(
		append(newObj.GetFinalizers(), sriovnetworkv1.OPERATORCONFIGFINALIZERNAME),
	)

	logger.WithName("syncOperatorConfigFinalizers").
		Info("Adding finalizer", "key", sriovnetworkv1.OPERATORCONFIGFINALIZERNAME)

	patch := client.MergeFrom(defaultConfig)
	err := r.Patch(ctx, newObj, patch)
	if err != nil {
		return fmt.Errorf("can't patch SriovOperatorConfig to add finalizer [%s]: %w", sriovnetworkv1.OPERATORCONFIGFINALIZERNAME, err)
	}

	// Refresh the defaultConfig object with the latest changes
	return r.Get(ctx, types.NamespacedName{Namespace: defaultConfig.Namespace, Name: defaultConfig.Name}, defaultConfig)
}

func (r *SriovOperatorConfigReconciler) handleSriovOperatorConfigDeletion(ctx context.Context,
	defaultConfig *sriovnetworkv1.SriovOperatorConfig, logger logr.Logger) (ctrl.Result, error) {
	var err error
	if sriovnetworkv1.StringInArray(sriovnetworkv1.OPERATORCONFIGFINALIZERNAME, defaultConfig.ObjectMeta.Finalizers) {
		// our finalizer is present, so lets handle any external dependency
		logger.Info("delete SriovOperatorConfig CR", "Namespace", defaultConfig.Namespace, "Name", defaultConfig.Name)
		// make sure webhooks objects are deleted prior of removing finalizer
		err = r.deleteAllWebhooks(ctx)
		if err != nil {
			return reconcile.Result{}, err
		}
		// Clean up cluster-scoped DRA objects (DeviceClass, ClusterRole/Binding) that
		// are not garbage-collected when this namespaced config is removed.
		if err = cleanupExtendedResourceDeviceClasses(ctx, r.Client); err != nil {
			logger.Error(err, "Failed to cleanup extended resource DeviceClasses")
			return reconcile.Result{}, err
		}
		if err = cleanupDRADriverObjs(ctx, r.Client, defaultConfig, r.renderManifests); err != nil {
			logger.Error(err, "Failed to cleanup DRA driver objects")
			return reconcile.Result{}, err
		}
		// remove our finalizer from the list and update it.
		defaultConfig.ObjectMeta.Finalizers, _ = sriovnetworkv1.RemoveString(sriovnetworkv1.OPERATORCONFIGFINALIZERNAME, defaultConfig.ObjectMeta.Finalizers)
		if err := r.Update(ctx, defaultConfig); err != nil {
			return reconcile.Result{}, err
		}
	}

	return reconcile.Result{}, err
}

func (r SriovOperatorConfigReconciler) deleteAllWebhooks(ctx context.Context) error {
	var err error
	obj := &uns.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Kind: "MutatingWebhookConfiguration", Version: "v1"})
	obj.SetName(consts.OperatorWebHookName)
	err = errors.Join(
		err, r.deleteWebhookObject(ctx, obj),
	)

	obj = &uns.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Kind: "ValidatingWebhookConfiguration", Version: "v1"})
	obj.SetName(consts.OperatorWebHookName)
	err = errors.Join(
		err, r.deleteWebhookObject(ctx, obj),
	)

	obj = &uns.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Kind: "MutatingWebhookConfiguration", Version: "v1"})
	obj.SetName(consts.InjectorWebHookName)
	err = errors.Join(
		err, r.deleteWebhookObject(ctx, obj),
	)

	return err
}
