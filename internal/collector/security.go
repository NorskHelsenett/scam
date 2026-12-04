package collector

import (
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// Security posture emitted on Container records. Pointer fields are
// nil when the setting is unset in the spec: "unset" and "false" mean
// different things (an unset runAsNonRoot inherits from the pod and
// then the image; an explicit false is a choice), and the NHN Kyverno
// Restricted policies treat them differently. Effective values are left
// to the consumer, which has both the container and the pod view.
//
// Every array is sorted (on a copy: the inputs belong to the informer
// cache) so an unchanged pod always renders byte-identical JSON; SPAM
// rewrites a row on any byte change.

type containerSecurity struct {
	Privileged               *bool    `json:"privileged,omitempty"`
	AllowPrivilegeEscalation *bool    `json:"allow_privilege_escalation,omitempty"`
	RunAsNonRoot             *bool    `json:"run_as_non_root,omitempty"`
	RunAsUser                *int64   `json:"run_as_user,omitempty"`
	RunAsGroup               *int64   `json:"run_as_group,omitempty"`
	ReadOnlyRootFilesystem   *bool    `json:"read_only_root_filesystem,omitempty"`
	CapabilitiesAdd          []string `json:"capabilities_add,omitempty"`
	CapabilitiesDrop         []string `json:"capabilities_drop,omitempty"`
	SeccompProfile           string   `json:"seccomp_profile,omitempty"`
	AppArmorProfile          string   `json:"apparmor_profile,omitempty"`
	ProcMount                string   `json:"proc_mount,omitempty"`
	SELinuxType              string   `json:"se_linux_type,omitempty"`
}

type hostPathVolume struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type,omitempty"`
}

type podSecurity struct {
	ServiceAccount               string           `json:"service_account,omitempty"`
	AutomountServiceAccountToken *bool            `json:"automount_service_account_token,omitempty"`
	HostNetwork                  bool             `json:"host_network,omitempty"`
	HostPID                      bool             `json:"host_pid,omitempty"`
	HostIPC                      bool             `json:"host_ipc,omitempty"`
	HostUsers                    *bool            `json:"host_users,omitempty"`
	ShareProcessNamespace        *bool            `json:"share_process_namespace,omitempty"`
	RunAsNonRoot                 *bool            `json:"run_as_non_root,omitempty"`
	RunAsUser                    *int64           `json:"run_as_user,omitempty"`
	RunAsGroup                   *int64           `json:"run_as_group,omitempty"`
	FSGroup                      *int64           `json:"fs_group,omitempty"`
	SupplementalGroups           []int64          `json:"supplemental_groups,omitempty"`
	SeccompProfile               string           `json:"seccomp_profile,omitempty"`
	AppArmorProfile              string           `json:"apparmor_profile,omitempty"`
	SELinuxType                  string           `json:"se_linux_type,omitempty"`
	Sysctls                      []string         `json:"sysctls,omitempty"`
	HostPathVolumes              []hostPathVolume `json:"host_path_volumes,omitempty"`
}

// PodSecurityOf builds the pod-level security view. Reads only fields
// TrimPod keeps.
func PodSecurityOf(p *corev1.Pod) podSecurity {
	out := podSecurity{
		ServiceAccount:               p.Spec.ServiceAccountName,
		AutomountServiceAccountToken: p.Spec.AutomountServiceAccountToken,
		HostNetwork:                  p.Spec.HostNetwork,
		HostPID:                      p.Spec.HostPID,
		HostIPC:                      p.Spec.HostIPC,
		HostUsers:                    p.Spec.HostUsers,
		ShareProcessNamespace:        p.Spec.ShareProcessNamespace,
	}
	if sc := p.Spec.SecurityContext; sc != nil {
		out.RunAsNonRoot = sc.RunAsNonRoot
		out.RunAsUser = sc.RunAsUser
		out.RunAsGroup = sc.RunAsGroup
		out.FSGroup = sc.FSGroup
		out.SupplementalGroups = slices.Sorted(slices.Values(sc.SupplementalGroups))
		out.SeccompProfile = seccompString(sc.SeccompProfile)
		out.AppArmorProfile = appArmorString(sc.AppArmorProfile)
		if sc.SELinuxOptions != nil {
			out.SELinuxType = sc.SELinuxOptions.Type
		}
		for _, s := range sc.Sysctls {
			out.Sysctls = append(out.Sysctls, s.Name+"="+s.Value)
		}
		slices.Sort(out.Sysctls)
	}
	for _, v := range p.Spec.Volumes {
		if v.HostPath == nil {
			continue
		}
		hv := hostPathVolume{Name: v.Name, Path: v.HostPath.Path}
		if v.HostPath.Type != nil {
			hv.Type = string(*v.HostPath.Type)
		}
		out.HostPathVolumes = append(out.HostPathVolumes, hv)
	}
	slices.SortFunc(out.HostPathVolumes, func(a, b hostPathVolume) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// containerSecurityOf flattens a container's securityContext; nil when
// the container sets none.
func containerSecurityOf(sc *corev1.SecurityContext) *containerSecurity {
	if sc == nil {
		return nil
	}
	out := &containerSecurity{
		Privileged:               sc.Privileged,
		AllowPrivilegeEscalation: sc.AllowPrivilegeEscalation,
		RunAsNonRoot:             sc.RunAsNonRoot,
		RunAsUser:                sc.RunAsUser,
		RunAsGroup:               sc.RunAsGroup,
		ReadOnlyRootFilesystem:   sc.ReadOnlyRootFilesystem,
		SeccompProfile:           seccompString(sc.SeccompProfile),
		AppArmorProfile:          appArmorString(sc.AppArmorProfile),
	}
	if sc.Capabilities != nil {
		for _, c := range sc.Capabilities.Add {
			out.CapabilitiesAdd = append(out.CapabilitiesAdd, string(c))
		}
		for _, c := range sc.Capabilities.Drop {
			out.CapabilitiesDrop = append(out.CapabilitiesDrop, string(c))
		}
		slices.Sort(out.CapabilitiesAdd)
		slices.Sort(out.CapabilitiesDrop)
	}
	if sc.ProcMount != nil {
		out.ProcMount = string(*sc.ProcMount)
	}
	if sc.SELinuxOptions != nil {
		out.SELinuxType = sc.SELinuxOptions.Type
	}
	return out
}

func containerHostPorts(ports []corev1.ContainerPort) []int32 {
	var out []int32
	for _, p := range ports {
		if p.HostPort != 0 {
			out = append(out, p.HostPort)
		}
	}
	slices.Sort(out)
	return out
}

// seccompString renders "RuntimeDefault", "Unconfined", or
// "Localhost/<profile>".
func seccompString(p *corev1.SeccompProfile) string {
	if p == nil {
		return ""
	}
	if p.Type == corev1.SeccompProfileTypeLocalhost && p.LocalhostProfile != nil {
		return string(p.Type) + "/" + *p.LocalhostProfile
	}
	return string(p.Type)
}

func appArmorString(p *corev1.AppArmorProfile) string {
	if p == nil {
		return ""
	}
	if p.Type == corev1.AppArmorProfileTypeLocalhost && p.LocalhostProfile != nil {
		return string(p.Type) + "/" + *p.LocalhostProfile
	}
	return string(p.Type)
}
