// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package convert

import "go.yaml.in/yaml/v3"

// What of podman's kube YAML convert reads. Each struct keeps the fields it
// does not name in rest, so that each of them can be warned of.

type object struct {
	APIVersion string            `yaml:"apiVersion"`
	Kind       string            `yaml:"kind"`
	Metadata   meta              `yaml:"metadata"`
	Spec       yaml.Node         `yaml:"spec"`
	Data       map[string]string `yaml:"data"`
	StringData map[string]string `yaml:"stringData"`
	BinaryData map[string]any    `yaml:"binaryData"`
	Type       string            `yaml:"type"`
	Items      []yaml.Node       `yaml:"items"`
	// where it is in the input, such as "document 2, item 1".
	where string
	Rest  map[string]any `yaml:",inline"`
}

type meta struct {
	Name              string            `yaml:"name"`
	Labels            map[string]string `yaml:"labels"`
	Annotations       map[string]string `yaml:"annotations"`
	CreationTimestamp any               `yaml:"creationTimestamp"`
	Rest              map[string]any    `yaml:",inline"`
}

// workloadSpec is a Deployment's, DaemonSet's or Job's.
type workloadSpec struct {
	Replicas *int           `yaml:"replicas"`
	Selector any            `yaml:"selector"`
	Template template       `yaml:"template"`
	Rest     map[string]any `yaml:",inline"`
}

type template struct {
	Metadata meta           `yaml:"metadata"`
	Spec     podSpec        `yaml:"spec"`
	Rest     map[string]any `yaml:",inline"`
}

type podSpec struct {
	Containers      []kubeContainer `yaml:"containers"`
	InitContainers  []kubeContainer `yaml:"initContainers"`
	Volumes         []volume        `yaml:"volumes"`
	RestartPolicy   string          `yaml:"restartPolicy"`
	HostNetwork     bool            `yaml:"hostNetwork"`
	SecurityContext podSecurity     `yaml:"securityContext"`
	Rest            map[string]any  `yaml:",inline"`
}

type podSecurity struct {
	RunAsUser  *int64         `yaml:"runAsUser"`
	RunAsGroup *int64         `yaml:"runAsGroup"`
	Rest       map[string]any `yaml:",inline"`
}

type kubeContainer struct {
	Name            string         `yaml:"name"`
	Image           string         `yaml:"image"`
	Command         []string       `yaml:"command"`
	Args            []string       `yaml:"args"`
	WorkingDir      string         `yaml:"workingDir"`
	Env             []envVar       `yaml:"env"`
	EnvFrom         []envFrom      `yaml:"envFrom"`
	Ports           []port         `yaml:"ports"`
	VolumeMounts    []mount        `yaml:"volumeMounts"`
	Resources       resources      `yaml:"resources"`
	SecurityContext security       `yaml:"securityContext"`
	Rest            map[string]any `yaml:",inline"`
}

type envVar struct {
	Name      string         `yaml:"name"`
	Value     string         `yaml:"value"`
	ValueFrom *valueFrom     `yaml:"valueFrom"`
	Rest      map[string]any `yaml:",inline"`
}

type valueFrom struct {
	ConfigMapKeyRef *keyRef        `yaml:"configMapKeyRef"`
	SecretKeyRef    *keyRef        `yaml:"secretKeyRef"`
	Rest            map[string]any `yaml:",inline"`
}

type keyRef struct {
	Name     string         `yaml:"name"`
	Key      string         `yaml:"key"`
	Optional bool           `yaml:"optional"`
	Rest     map[string]any `yaml:",inline"`
}

type envFrom struct {
	Prefix       string         `yaml:"prefix"`
	ConfigMapRef *ref           `yaml:"configMapRef"`
	SecretRef    *ref           `yaml:"secretRef"`
	Rest         map[string]any `yaml:",inline"`
}

type ref struct {
	Name     string         `yaml:"name"`
	Optional bool           `yaml:"optional"`
	Rest     map[string]any `yaml:",inline"`
}

type port struct {
	Name          string         `yaml:"name"`
	ContainerPort int            `yaml:"containerPort"`
	HostPort      int            `yaml:"hostPort"`
	HostIP        string         `yaml:"hostIP"`
	Protocol      string         `yaml:"protocol"`
	Rest          map[string]any `yaml:",inline"`
}

type mount struct {
	Name      string         `yaml:"name"`
	MountPath string         `yaml:"mountPath"`
	ReadOnly  bool           `yaml:"readOnly"`
	SubPath   string         `yaml:"subPath"`
	Rest      map[string]any `yaml:",inline"`
}

type resources struct {
	Limits   map[string]string `yaml:"limits"`
	Requests map[string]string `yaml:"requests"`
	Rest     map[string]any    `yaml:",inline"`
}

type security struct {
	RunAsUser    *int64         `yaml:"runAsUser"`
	RunAsGroup   *int64         `yaml:"runAsGroup"`
	Capabilities capabilities   `yaml:"capabilities"`
	Privileged   *bool          `yaml:"privileged"`
	Rest         map[string]any `yaml:",inline"`
}

type capabilities struct {
	Add  []string       `yaml:"add"`
	Drop []string       `yaml:"drop"`
	Rest map[string]any `yaml:",inline"`
}

type volume struct {
	Name                  string         `yaml:"name"`
	HostPath              *hostPath      `yaml:"hostPath"`
	PersistentVolumeClaim *claim         `yaml:"persistentVolumeClaim"`
	EmptyDir              *emptyDir      `yaml:"emptyDir"`
	ConfigMap             *ref           `yaml:"configMap"`
	Secret                *secretVolume  `yaml:"secret"`
	Rest                  map[string]any `yaml:",inline"`
}

type hostPath struct {
	Path string         `yaml:"path"`
	Type string         `yaml:"type"`
	Rest map[string]any `yaml:",inline"`
}

type claim struct {
	ClaimName string         `yaml:"claimName"`
	ReadOnly  bool           `yaml:"readOnly"`
	Rest      map[string]any `yaml:",inline"`
}

type emptyDir struct {
	Medium    string         `yaml:"medium"`
	SizeLimit string         `yaml:"sizeLimit"`
	Rest      map[string]any `yaml:",inline"`
}

type secretVolume struct {
	SecretName string         `yaml:"secretName"`
	Rest       map[string]any `yaml:",inline"`
}

// pvcSpec is what of a PersistentVolumeClaim convert says.
type pvcSpec struct {
	Resources struct {
		Requests map[string]string `yaml:"requests"`
	} `yaml:"resources"`
}
