package lifecycle

import (
	"fmt"
	"strconv"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/decoder"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/object"
	"github.com/cloudnative-pg/cnpg-i/pkg/lifecycle"

	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/config"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	sidecarContainerName = "pg-doorman"
	scratchVolumeName    = "pg-doorman-scratch"
	scratchMountPath     = "/tmp"
	// scratchSizeLimit fits the config, the TLS files and up to four copies of
	// the ~11MB pg_doorman binary: an in-place upgrade keeps the running one,
	// the downloaded one and a temporary file at the same time.
	scratchSizeLimit  = "64Mi"
	tlsVolumeName     = "pg-doorman-server-tls"
	tlsMountPath      = "/etc/pg-doorman-tls"
	configVolumeName  = "pg-doorman-config"
	configMountPath   = "/etc/pg-doorman-config"
	podInfoVolumeName = "pg-doorman-podinfo"
	podInfoMountPath  = "/etc/pg-doorman-podinfo"
	// instanceRoleLabel is the CNPG pod label carrying primary/replica.
	instanceRoleLabel = "cnpg.io/instanceRole"
)

// serverTLSSecretName returns the cluster's server TLS secret: the CNPG
// convention <cluster>-server unless overridden in spec.certificates.
func serverTLSSecretName(cluster *cnpgv1.Cluster) string {
	if cluster.Spec.Certificates != nil && cluster.Spec.Certificates.ServerTLSSecret != "" {
		return cluster.Spec.Certificates.ServerTLSSecret
	}
	return cluster.Name + "-server"
}

func reconcilePod(
	request *lifecycle.OperatorLifecycleRequest,
	cfg *config.PluginConfiguration,
	cluster *cnpgv1.Cluster,
) (*lifecycle.OperatorLifecycleResponse, error) {
	pod, err := decoder.DecodePodJSON(request.GetObjectDefinition())
	if err != nil {
		return nil, fmt.Errorf("cannot decode pod: %w", err)
	}

	mutatedPod := pod.DeepCopy()
	injectSidecar(&mutatedPod.Spec, cfg, cluster)

	patch, err := object.CreatePatch(mutatedPod, pod)
	if err != nil {
		return nil, fmt.Errorf("cannot create patch: %w", err)
	}

	return &lifecycle.OperatorLifecycleResponse{
		JsonPatch: patch,
	}, nil
}

func injectSidecar(spec *corev1.PodSpec, cfg *config.PluginConfiguration, cluster *cnpgv1.Cluster) {

	// Add tmpfs scratch volume for /tmp: the working config copy carries
	// plaintext passwords and must never be written to the node disk
	// (a disk-backed emptyDir lands under /var/lib/kubelet and in snapshots).
	if !hasVolume(spec.Volumes, scratchVolumeName) {
		spec.Volumes = append(spec.Volumes, corev1.Volume{
			Name: scratchVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumMemory,
					// tmpfs pages count towards the sidecar memory limit.
					SizeLimit: ptr.To(resource.MustParse(scratchSizeLimit)),
				},
			},
		})
	}

	// Mount the CNPG server certificate so pg_doorman can terminate TLS on the
	// pooler port with the same identity clients already trust (sslrootcert).
	// Secret volumes are optional: a missing required one would keep every
	// container of the pod, PostgreSQL included, from starting. The wrapper
	// waits for the files instead.
	ensureVolume(spec, corev1.Volume{
		Name: tlsVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: serverTLSSecretName(cluster),
				Optional:   ptr.To(true),
			},
		},
	})

	// Expose the CNPG instance role label as a file: the wrapper watches it
	// and drops pooler sessions when this instance is demoted.
	ensureVolume(spec, corev1.Volume{
		Name: podInfoVolumeName,
		VolumeSource: corev1.VolumeSource{
			DownwardAPI: &corev1.DownwardAPIVolumeSource{
				Items: []corev1.DownwardAPIVolumeFile{
					{
						Path: "role",
						FieldRef: &corev1.ObjectFieldSelector{
							FieldPath: "metadata.labels['" + instanceRoleLabel + "']",
						},
					},
				},
			},
		},
	})

	// Mount the rendered config Secret: the wrapper has no kube client and
	// applies whatever the plugin controller rendered for this cluster.
	ensureVolume(spec, corev1.Volume{
		Name: configVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: cluster.Name + "-doorman-config",
				Optional:   ptr.To(true),
			},
		},
	})

	// Build sidecar container
	sidecar := corev1.Container{
		Name:  sidecarContainerName,
		Image: cfg.SidecarImage,
		Ports: []corev1.ContainerPort{
			{
				Name:          "pooler",
				ContainerPort: int32(cfg.PoolerPort), //nolint:gosec // validated to 1..65535
				Protocol:      corev1.ProtocolTCP,
			},
			{
				// Not "metrics": the CNPG postgres container already declares
				// that name (9187), and the CNPG PodMonitor (port: metrics)
				// would scrape both, mixing series and breaking TLS scrapes.
				Name:          "pgd-metrics",
				ContainerPort: int32(cfg.MetricsPort), //nolint:gosec // validated to 1..65535
				Protocol:      corev1.ProtocolTCP,
			},
			{
				// Named, so that a PodMonitor can scrape the wrapper metrics.
				Name:          "pgd-wrapper",
				ContainerPort: config.WrapperHealthPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Env: []corev1.EnvVar{
			{Name: "CONFIG_SOURCE", Value: configMountPath + "/pg_doorman.yaml"},
			{Name: "HEALTH_PORT", Value: strconv.Itoa(config.WrapperHealthPort)},
			// Read natively by pg_doorman (clap env) and by the wrapper.
			{Name: "LOG_LEVEL", Value: cfg.LogLevel},
			{Name: "TLS_CERT_PATH", Value: tlsMountPath + "/tls.crt"},
			{Name: "TLS_KEY_PATH", Value: tlsMountPath + "/tls.key"},
			{Name: "ROLE_FILE", Value: podInfoMountPath + "/role"},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      scratchVolumeName,
				MountPath: scratchMountPath,
			},
			{
				Name:      tlsVolumeName,
				MountPath: tlsMountPath,
				ReadOnly:  true,
			},
			{
				Name:      configVolumeName,
				MountPath: configMountPath,
				ReadOnly:  true,
			},
			{
				Name:      podInfoVolumeName,
				MountPath: podInfoMountPath,
				ReadOnly:  true,
			},
		},
		Resources: cfg.Resources,
		// No readiness probe: native sidecar readiness gates readiness of the
		// whole pod, so a broken pooler would drop a healthy PostgreSQL from
		// all Service endpoints (-rw/-ro/-r) and stall rolling updates.
		// No startup probe: it would block the PostgreSQL container start.
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/healthz",
					Port: intstr.FromInt32(config.WrapperHealthPort),
				},
			},
			InitialDelaySeconds: 10,
			PeriodSeconds:       30,
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Privileged:               ptr.To(false),
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
			},
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		},
		RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
	}

	// Inject as init container (sidecar pattern for K8s 1.29+)
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == sidecarContainerName {
			spec.InitContainers[i] = sidecar
			return
		}
	}
	spec.InitContainers = append(spec.InitContainers, sidecar)
}

func hasVolume(volumes []corev1.Volume, name string) bool {
	for i := range volumes {
		if volumes[i].Name == name {
			return true
		}
	}
	return false
}

// ensureVolume adds the volume or replaces an existing one with the same name.
func ensureVolume(spec *corev1.PodSpec, volume corev1.Volume) {
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == volume.Name {
			spec.Volumes[i] = volume
			return
		}
	}
	spec.Volumes = append(spec.Volumes, volume)
}
