---
title: Platform Abstraction
authors:
  - sriov-network-operator team
reviewers:
  - adrianchiris
  - e0ne
creation-date: 21-07-2025
last-updated: 16-11-2025
related-prs:
  - https://github.com/k8snetworkplumbingwg/sriov-network-operator/pull/902
  - https://github.com/k8snetworkplumbingwg/sriov-network-operator/pull/899
---

# Platform Abstraction

## Summary

This design document describes the platform abstraction layer in the SR-IOV Network Operator. It isolates platform-specific (infrastructure provider) logic, making it easier to add support for new infrastructure platforms.

## Motivation

The SR-IOV Network Operator was originally tightly coupled to specific infrastructure platforms. As the operator expanded to support virtualization platforms like OpenStack and AWS, the need for a clean abstraction layer became apparent.

### Use Cases

1. **Multi-Platform Support**: Enable the operator to run efficiently on different infrastructure platforms (bare metal, OpenStack, AWS, Oracle, etc.) with platform-specific optimizations

### Goals

* Create a clean abstraction layer that separates platform-specific logic from the core operator logic
* Re-implement existing support for bare metal and OpenStack platforms using the new abstraction layer
* Provide a plugin architecture that makes it easy to add new platforms
* Maintain backward compatibility with existing functionality
* Enable better testability through interface-based design

### Non-Goals

* Support all possible infrastructure platforms in the initial implementation
* Change existing SR-IOV CRD API structures or user-facing configuration interfaces

## Proposal

### Workflow Description

1. **Daemon Startup**: The SR-IOV daemon detects the platform type by examining the node's provider ID and environment variables
2. **Platform Initialization**: The appropriate platform implementation is instantiated using the factory pattern and initialized
3. **Device Discovery**: The platform interface discovers available SR-IOV devices using platform-specific methods
4. **Plugin Selection**: The platform selects appropriate vendor plugins based on discovered devices and platform constraints
5. **Configuration Application**: When SR-IOV configurations change, the daemon uses the platform interface to apply changes through the selected plugins

*NOTE:* The platform is detected at startup based on node metadata and environment variables.

```mermaid
flowchart TD
    A[Daemon Startup] --> B[Platform Detection]
    B --> C{Platform Type?}
    C -->|Bare Metal| D[Bare Metal Platform]
    C -->|OpenStack| E[OpenStack Platform]
    C -->|Other| F[Other Platform]

    D --> G[Platform Initialization]
    E --> G
    F --> G

    G --> L[Device Discovery]

    L --> M[Plugin Selection]
    M --> N[Ready for Configuration]

    N --> O[SR-IOV Config Change?]
    O -->|Yes| P[Apply Configuration via Platform]
    O -->|No| O

    P --> R[Update Device State]
    R --> O

    style A fill:#e1f5fe
    style N fill:#c8e6c9
    style P fill:#fff3e0
```

### API Extensions

#### Platform Interface

```golang
type Interface interface {
    // Init initializes the platform-specific configuration.
    // This is called once during daemon startup after the platform is created.
    // Returns an error if initialization fails.
    Init() error

    // Name returns the name of the platform implementation (e.g., "Baremetal", "OpenStack").
    // This is used for logging and identification purposes.
    Name() string

    // DiscoverSriovDevices discovers all SR-IOV capable devices on the host.
    // This is called during status updates to get the current state of SR-IOV devices.
    // Returns a list of discovered interfaces with their SR-IOV capabilities, or an error if discovery fails.
    DiscoverSriovDevices() ([]sriovnetworkv1.InterfaceExt, error)

    // DiscoverBridges discovers software bridges managed by the operator.
    // This is called during status updates when vars.ManageSoftwareBridges is enabled.
    // Returns a list of discovered bridges, or an error if discovery fails.
    // If the platform does not support bridge discovery, it should return an empty list and error of type ErrOperationNotSupportedByPlatform.
    DiscoverBridges() (sriovnetworkv1.Bridges, error)

    // GetVendorPlugins returns the plugins to use for this platform.
    // The first return value is the main plugin that will be applied last (e.g., generic plugin).
    // The second return value is a list of additional plugins to run (e.g., vendor-specific plugins).
    // This is called during daemon initialization to load the appropriate plugins for the platform.
    // Returns the main plugin, additional plugins, and an error if plugin loading fails.
    GetVendorPlugins(ns *sriovnetworkv1.SriovNetworkNodeState) (plugin.VendorPlugin, []plugin.VendorPlugin, error)

    // SystemdGetVendorPlugin returns the appropriate plugin for the given systemd configuration phase.
    // This is used when the daemon runs in systemd mode.
    // phase can be consts.PhasePre (before reboot) or consts.PhasePost (after reboot).
    // Returns the plugin to use for the specified phase, or an error if the phase is invalid.
    SystemdGetVendorPlugin(phase string) (plugin.VendorPlugin, error)
}
```

### Implementation Details/Notes/Constraints

#### Platform Implementations

1. **Bare Metal Platform (`pkg/platform/baremetal/`)**:
   - Uses standard SR-IOV device discovery via PCI scanning
   - Supports vendor-specific plugins (Intel, Mellanox/NVIDIA)
   - Handles bridge discovery and management
   - Supports both daemon and systemd configuration modes
   - Discovers actual physical SR-IOV devices with PF/VF relationships

2. **OpenStack Platform (`pkg/platform/openstack/`)**:
   - Uses virtual device discovery based on OpenStack metadata
   - Reads device information from config-drive or metadata service (`http://169.254.169.254/openstack/latest/`)
   - Uses virtual plugin for VF configuration
   - Does not support systemd mode or bridge management
   - Treats each VF as a standalone device with a single VF entry

3. **AWS Platform (`pkg/platform/aws/`)** ([PR #899](https://github.com/k8snetworkplumbingwg/sriov-network-operator/pull/899)):
   - Uses virtual device discovery based on AWS EC2 metadata service
   - Reads MAC addresses and subnet information from metadata service (`http://169.254.169.254/latest/meta-data/`)
   - Uses virtual plugin for VF configuration
   - Does not support systemd mode or bridge management
   - Treats each Elastic Network Adapter VF as a standalone device
   - Sets NetFilter field with AWS subnet ID for network isolation (format: `aws/NetworkID:<subnet-id>`)

#### Platform Detection

Platform detection occurs in the daemon startup code based on the node's provider ID. The daemon examines the `Spec.ProviderID` field of the node object and matches it against known platform identifiers.

The platform mapping is defined in `pkg/vars/vars.go`:

```golang
// PlatformsMap contains supported platforms for virtual VF
PlatformsMap = map[string]consts.PlatformTypes{
    "openstack": consts.VirtualOpenStack,
    "aws": consts.AWS,  // Added in PR #899
}
```

Detection logic:
```golang
// Platform detection logic
for key, pType := range vars.PlatformsMap {
    if strings.Contains(strings.ToLower(nodeInfo.Spec.ProviderID), strings.ToLower(key)) {
        vars.PlatformType = pType
    }
}
```

Examples of provider IDs:
- AWS: `aws:///us-east-1a/i-0123456789abcdef0`
- OpenStack: `openstack:///instance-uuid`
- Bare Metal: No provider ID or unmatched provider ID (defaults to `consts.Baremetal`)

#### Factory Pattern

Platforms are instantiated through a factory, facilitating easy extensions for new implementations:

```golang
// Platform factory (pkg/platform/platform.go)
func New(platformType consts.PlatformTypes, hostHelpers helper.HostHelpersInterface) (Interface, error) {
    switch platformType {
    case consts.Baremetal:
        return baremetal.New(hostHelpers)
    case consts.VirtualOpenStack:
        return openstack.New(hostHelpers)
    case consts.AWS:
        return aws.New(hostHelpers)  // Added in PR #899
    default:
        return nil, fmt.Errorf("unknown platform type %s", platformType)
    }
}
```

### Upgrade & Downgrade considerations

Existing configurations and behaviors are preserved, with the abstraction layer providing the same functionality through the new interface structure.

No user-facing API changes are required, and existing SR-IOV configurations will continue to work without modification.

## Benefits for Adding New Platforms

### 1. Clear Separation of Concerns

The abstraction separates infrastructure-specific logic (platform) from the core operator logic, making it easier to reason about and implement support for new platforms.

### 2. Standardized Interface

New platforms only need to implement the well-defined `Platform Interface`, which includes:
- Device discovery methods
- Plugin selection logic
- Platform-specific initialization

### 3. Minimal Core Changes

Adding a new platform requires:
1. Creating a new package under `pkg/platform/<platform-name>/`
2. Implementing the `Platform Interface`
3. Adding the platform to the factory function
4. Adding platform detection logic

No changes to core operator logic, existing platforms, or user-facing APIs are required.

### 4. Plugin Architecture

The platform interface includes plugin selection methods, allowing each platform to:
- Choose appropriate vendor plugins
- Use platform-specific plugins (like the virtual plugin for OpenStack)
- Support different configuration modes (daemon vs systemd)

### 5. Independent Development and Testing

Each platform implementation is self-contained, enabling:
- Independent development of platform support
- Platform-specific unit tests
- Mock-based testing of platform interactions
- Easier debugging and maintenance

### Example: Adding a New Platform

Adding support for a new platform follows a standardized process demonstrated by the AWS implementation:

1. **Create Platform Package**: Create a new package under `pkg/platform/<platform-name>/` that implements the Platform Interface
   - Example: `pkg/platform/aws/aws.go`

2. **Platform Detection**: Add platform detection logic to `pkg/vars/vars.go` PlatformsMap
   - Example: `"aws": consts.AWS`

3. **Factory Registration**: Register the new platform in `pkg/platform/platform.go` factory function
   - Example: Add case statement for `consts.AWS`

4. **Implement Platform Interface**:
   - `Init()`: Load device info from metadata service or checkpoint
   - `Name()`: Return platform name
   - `DiscoverSriovDevices()`: Implement platform-specific device discovery
   - `DiscoverBridges()`: Return error if not supported
   - `GetVendorPlugins()`: Return appropriate plugins (typically virtual plugin for cloud)
   - `SystemdGetVendorPlugin()`: Return error if not supported

5. **Add Platform Constants**: Update `pkg/consts/platforms.go` with new platform type
   - Example: `AWS PlatformTypes = "AWS"`

6. **Testing**: Add comprehensive unit tests including:
   - Initialization tests (with and without checkpoint)
   - Device discovery tests
   - Metadata service interaction tests (using mocks)
   - Error handling tests
   - Plugin selection tests

7. **Helper Extensions**: Add any needed helper functions for platform-specific operations
   - Example: `DiscoverSriovVirtualDevices()` for virtual VF discovery

This standardized approach ensures that new platforms integrate seamlessly with the existing operator architecture without requiring changes to core logic or other platform implementations.

## Implementation Status

### Merged (PR #902)

The base platform abstraction has been implemented and merged:

- ✅ Platform Interface definition (`pkg/platform/platform.go`)
- ✅ Bare Metal Platform implementation (`pkg/platform/baremetal/`)
- ✅ OpenStack Platform implementation (`pkg/platform/openstack/`)
- ✅ Factory pattern
- ✅ Platform detection logic
- ✅ Comprehensive unit tests
- ✅ Mock interfaces for testing
- ✅ Integration with daemon and operator controllers
