/*
Copyright 2026, FORTH-ICS.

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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NVMeDeviceState defines the allocation state of the device.
type NVMeDeviceState string

const (
	// NVMeDeviceStateAvailable means the device is ready to be claimed.
	NVMeDeviceStateAvailable NVMeDeviceState = "Available"
	// NVMeDeviceStateClaimed means the device has been claimed by an admin.
	NVMeDeviceStateClaimed NVMeDeviceState = "Claimed"
	// NVMeDeviceStateUnavailable means the device is no longer visible to its reporting agent.
	NVMeDeviceStateUnavailable NVMeDeviceState = "Unavailable"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// NVMeDeviceSpec defines the desired state of NVMeDevice
type NVMeDeviceSpec struct {
	// NodeName is the name of the Kubernetes node where the device is attached.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`

	// PCIAddress is the PCIe address of the NVMe controller (e.g., "0000:01:00.0").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern="^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\\.[0-7]$"
	PCIAddress string `json:"pciAddress"`

	// SerialNumber is the device's hardware serial number. Used for claim matching.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	SerialNumber string `json:"serialNumber"`

	// Model is the model name/number of the NVMe device.
	// +optional
	Model string `json:"model,omitempty"`

	// TotalCapacity is the allocatable capacity of namespace ID 1 after reserving
	// backend metadata space. DISTORT manages this namespace consistently under
	// kernel and SPDK; other namespaces are not advertised or modified.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="totalCapacity must be positive"
	TotalCapacity resource.Quantity `json:"totalCapacity"`

	// NUMANode indicates the NUMA topology node the device is connected to.
	// +optional
	NUMANode int `json:"numaNode,omitempty"`
}

// MaxDeviceReservations keeps the bounded status list below the API object size limit.
const MaxDeviceReservations = 2048

// DeviceReservation commits rounded capacity and a backend to one partition lifetime.
type DeviceReservation struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	PartitionUID string `json:"partitionUID"`
	// +kubebuilder:validation:Enum=kernel;spdk
	Backend string `json:"backend"`
	// +kubebuilder:validation:Minimum=4194304
	// +kubebuilder:validation:MultipleOf=4194304
	Bytes int64 `json:"bytes"`
	// Identity binds the partition, device incarnation, PCI slot, node, serial and exact claim.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	Identity string `json:"identity"`
}

// NVMeDeviceStatus defines the observed state of NVMeDevice.
type NVMeDeviceStatus struct {
	// State represents the current lifecycle state of the device.
	// +kubebuilder:validation:Enum=Available;Claimed;Unavailable
	// +kubebuilder:default=Available
	State NVMeDeviceState `json:"state,omitempty"`

	// ClaimRef identifies the exact active claim that owns this device.
	// +optional
	ClaimRef *NVMeDeviceClaimReference `json:"claimRef,omitempty"`

	// FreeCapacity is the remaining unallocated capacity on the device.
	FreeCapacity resource.Quantity `json:"freeCapacity,omitempty"`

	// Reservations includes pending placements and remains charged through cleanup.
	// +kubebuilder:validation:MaxItems=2048
	// +listType=map
	// +listMapKey=partitionUID
	// +optional
	Reservations []DeviceReservation `json:"reservations,omitempty"`

	// ActiveBackend tracks which target technology currently owns this controller ("spdk", "kernel", or "none").
	// +optional
	ActiveBackend string `json:"activeBackend,omitempty"`

	// SPDKBindingFingerprint records a verified userspace driver link for
	// same-boot cleanup after an agent restart. It cannot authorize a bind.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	// +optional
	SPDKBindingFingerprint string `json:"spdkBindingFingerprint,omitempty"`

	// Conditions represent the current state of the NVMeDevice resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Node",type="string",JSONPath=".spec.nodeName",description="Node where attached"
// +kubebuilder:printcolumn:name="PCI",type="string",JSONPath=".spec.pciAddress",description="PCIe Address"
// +kubebuilder:printcolumn:name="Capacity",type="string",JSONPath=".spec.totalCapacity",description="Total Capacity"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state",description="Device State"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NVMeDevice is the Schema for the nvmedevices API
type NVMeDevice struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of NVMeDevice
	// +required
	Spec NVMeDeviceSpec `json:"spec"`

	// status defines the observed state of NVMeDevice
	// +optional
	Status NVMeDeviceStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// NVMeDeviceList contains a list of NVMeDevice
type NVMeDeviceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []NVMeDevice `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NVMeDevice{}, &NVMeDeviceList{})
}
