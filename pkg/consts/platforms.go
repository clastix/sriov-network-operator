package consts

// PlatformTypes represents the type of platform the cluster is running on (baremetal, virtual, etc.)
type PlatformTypes string

const (
	// Baremetal represents a bare metal platform
	Baremetal PlatformTypes = "Baremetal"
	// VirtualOpenStack represents a virtual OpenStack platform
	VirtualOpenStack PlatformTypes = "Virtual/Openstack"
	// AWS represents an AWS platform
	AWS PlatformTypes = "AWS"
)
