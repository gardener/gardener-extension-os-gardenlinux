// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package operatingsystemconfig

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"path/filepath"
	"slices"
	"text/template"

	"github.com/gardener/gardener/extensions/pkg/controller/operatingsystemconfig"
	nodeagentconfigv1alpha1 "github.com/gardener/gardener/pkg/apis/config/nodeagent/v1alpha1"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	nodeagentcomponent "github.com/gardener/gardener/pkg/component/extensions/operatingsystemconfig/original/components/nodeagent"
	"github.com/gardener/gardener/pkg/component/extensions/operatingsystemconfig/original/components/rootcertificates"
	"github.com/gardener/gardener/pkg/utils"
	versionutils "github.com/gardener/gardener/pkg/utils/version"
	"github.com/go-logr/logr"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/gardener/gardener-extension-os-gardenlinux/pkg/gardenlinux"
	"github.com/gardener/gardener-extension-os-gardenlinux/pkg/memoryone"
)

type actuator struct {
	client client.Client
}

// NewActuator creates a new Actuator that updates the status of the handled OperatingSystemConfig resources.
func NewActuator(mgr manager.Manager) operatingsystemconfig.Actuator {
	return &actuator{
		client: mgr.GetClient(),
	}
}

func (a *actuator) Reconcile(ctx context.Context, _ logr.Logger, osc *extensionsv1alpha1.OperatingSystemConfig) ([]byte, []extensionsv1alpha1.Unit, []extensionsv1alpha1.File, *extensionsv1alpha1.InPlaceUpdatesStatus, error) {
	switch purpose := osc.Spec.Purpose; purpose {
	case extensionsv1alpha1.OperatingSystemConfigPurposeProvision:
		userData, err := a.handleProvisionOSC(ctx, osc)
		return []byte(userData), nil, nil, nil, err

	case extensionsv1alpha1.OperatingSystemConfigPurposeReconcile:
		extensionUnits, extensionFiles, inPlaceUpdates, err := a.handleReconcileOSC(osc)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return nil, extensionUnits, extensionFiles, inPlaceUpdates, nil

	default:
		return nil, nil, nil, nil, fmt.Errorf("unknown purpose: %s", purpose)
	}
}

func (a *actuator) Delete(_ context.Context, _ logr.Logger, _ *extensionsv1alpha1.OperatingSystemConfig) error {
	return nil
}

func (a *actuator) Migrate(ctx context.Context, log logr.Logger, osc *extensionsv1alpha1.OperatingSystemConfig) error {
	return a.Delete(ctx, log, osc)
}

func (a *actuator) ForceDelete(ctx context.Context, log logr.Logger, osc *extensionsv1alpha1.OperatingSystemConfig) error {
	return a.Delete(ctx, log, osc)
}

func (a *actuator) Restore(ctx context.Context, log logr.Logger, osc *extensionsv1alpha1.OperatingSystemConfig) ([]byte, []extensionsv1alpha1.Unit, []extensionsv1alpha1.File, *extensionsv1alpha1.InPlaceUpdatesStatus, error) {
	return a.Reconcile(ctx, log, osc)
}

func (a *actuator) handleProvisionOSC(ctx context.Context, osc *extensionsv1alpha1.OperatingSystemConfig) (string, error) {
	writeFilesToDiskScript, err := operatingsystemconfig.FilesToDiskScript(ctx, a.client, osc.Namespace, osc.Spec.Files)
	if err != nil {
		return "", err
	}
	writeUnitsToDiskScript := operatingsystemconfig.UnitsToDiskScript(osc.Spec.Units)

	script := "#!/bin/bash\n" + string(scriptContentContainerd) + writeFilesToDiskScript + `
` + writeUnitsToDiskScript + `
grep -sq "^nfsd$" /etc/modules || echo "nfsd" >>/etc/modules
modprobe nfsd || echo "failed to load nfsd module"

systemctl daemon-reload
systemctl enable containerd && systemctl restart containerd
`
	for _, unit := range osc.Spec.Units {
		script += fmt.Sprintf(`systemctl enable '%s' && systemctl restart --no-block '%s'
`, unit.Name, unit.Name)
	}

	// The provisioning script must run only once.
	script = operatingsystemconfig.WrapProvisionOSCIntoOneshotScript(script)

	if osc.Spec.Type == memoryone.OSTypeMemoryOneGardenLinux {
		return wrapIntoMemoryOneHeaderAndFooter(osc, script)
	}

	return script, nil
}

func wrapIntoMemoryOneHeaderAndFooter(osc *extensionsv1alpha1.OperatingSystemConfig, in string) (string, error) {
	config, err := memoryone.Configuration(osc)
	if err != nil {
		return "", err
	}

	out := `Content-Type: multipart/mixed; boundary="==BOUNDARY=="
MIME-Version: 1.0
--==BOUNDARY==
Content-Type: text/x-vsmp; section=vsmp`

	if config != nil && config.SystemMemory != nil {
		out += fmt.Sprintf(`
system_memory=%s`, *config.SystemMemory)
	}
	if config != nil && config.MemoryTopology != nil {
		out += fmt.Sprintf(`
mem_topology=%s`, *config.MemoryTopology)
	}

	out += `
--==BOUNDARY==
Content-Type: text/x-shellscript
` + in + `
--==BOUNDARY==`

	return out, nil
}

var (
	scriptContentInPlaceUpdate     []byte
	scriptContentContainerd        []byte
	scriptContentRestrictTrustBundle []byte
	etcSetupHookTpl                *template.Template
)

func init() {
	var err error

	scriptContentInPlaceUpdate, err = gardenlinux.Templates.ReadFile(filepath.Join("scripts", "inplace-update.sh"))
	utilruntime.Must(err)

	scriptContentContainerd, err = gardenlinux.Templates.ReadFile(filepath.Join("scripts", "containerd-setup.sh"))
	utilruntime.Must(err)

	scriptContentRestrictTrustBundle, err = gardenlinux.Templates.ReadFile(filepath.Join("scripts", "restrict-trust-bundle.sh"))
	utilruntime.Must(err)

	hookTplContent, err := gardenlinux.Templates.ReadFile(filepath.Join("scripts", "etc-setup-hook.tpl.sh"))
	utilruntime.Must(err)
	etcSetupHookTpl = template.Must(template.New("etc-setup-hook").Parse(string(hookTplContent)))
}

// lastComputedOSCChangesFilePath is the path of gardener-node-agent's computed-changes state file.

// TODO(acumino): Use the exported constant from gardener-node-agent once it is available in future gardener releaases.
const lastComputedOSCChangesFilePath = nodeagentconfigv1alpha1.BaseDir + "/last-computed-osc-changes.yaml"

// etcSetupHookData is the typed template data passed to etcSetupHookTpl.
type etcSetupHookData struct {
	// NodeAgentUnitName is the systemd unit name of gardener-node-agent (bound to gardener core's exported constant).
	NodeAgentUnitName string
	// WriteNodeAgentUnit is a bash snippet (from UnitsToDiskScript) that writes the gardener-node-agent
	// systemd unit file to /etc/systemd/system.
	WriteNodeAgentUnit string
	// NodeAgentBinaryPath is the on-disk path of the gardener-node-agent binary (under /opt, survives the /etc wipe).
	// The hook verifies it exists and is executable before starting the unit so a missing binary fails loudly instead
	// of a silently crash-looping unit.
	NodeAgentBinaryPath string
	// NodeAgentConfigDir is gardener-node-agent's --config-dir (its BaseDir, under /var/lib, survives the /etc wipe).
	// The hook verifies the config file is present there before starting the unit.
	NodeAgentConfigDir string
	// LastAppliedOSCFilePath and LastComputedOSCChangesFilePath are gardener-node-agent's state files. The hook removes
	// both so that gardener-node-agent recomputes and re-applies the full OperatingSystemConfig onto the wiped /etc.
	LastAppliedOSCFilePath         string
	LastComputedOSCChangesFilePath string
	// UpdateCACertificatesScriptPath is the path of the script that rebuilds the OS system trust store from the CA
	// sources under /var (bound to gardener core's exported constant). The hook re-runs it after the /etc wipe so a
	// custom/registry CA is trusted again before gardener-node-agent pulls its own image.
	UpdateCACertificatesScriptPath string
	// ContainerdSetup is the shell snippet that writes the default containerd config and the ExecStart drop-in.
	ContainerdSetup string
}

// generateEtcSetupHookScript renders the etc-setup hook that restores the minimum /etc state needed to bring
// gardener-node-agent back up after the GardenLinux /etc overlay is wiped during a wipe-based in-place OS upgrade.
// It mirrors what gardener-node-init does on a fresh node (write and start the gardener-node-agent unit, plus a
// minimal containerd config so containerd can start).
func generateEtcSetupHookScript(units []extensionsv1alpha1.Unit) ([]byte, error) {
	gnaUnitIndex := slices.IndexFunc(units, func(unit extensionsv1alpha1.Unit) bool {
		return unit.Name == nodeagentconfigv1alpha1.UnitName && unit.Content != nil
	})
	if gnaUnitIndex == -1 {
		return nil, fmt.Errorf("OperatingSystemConfig does not contain the %q unit with content, cannot generate etc-setup hook", nodeagentconfigv1alpha1.UnitName)
	}

	var buf bytes.Buffer
	if err := etcSetupHookTpl.Execute(&buf, etcSetupHookData{
		NodeAgentUnitName:              nodeagentconfigv1alpha1.UnitName,
		WriteNodeAgentUnit:             operatingsystemconfig.UnitsToDiskScript([]extensionsv1alpha1.Unit{units[gnaUnitIndex]}),
		NodeAgentBinaryPath:            nodeagentcomponent.PathBinary,
		NodeAgentConfigDir:             nodeagentconfigv1alpha1.BaseDir,
		LastAppliedOSCFilePath:         nodeagentconfigv1alpha1.LastAppliedOperatingSystemConfigFilePath,
		LastComputedOSCChangesFilePath: lastComputedOSCChangesFilePath,
		UpdateCACertificatesScriptPath: rootcertificates.PathUpdateLocalCACertificates,
		ContainerdSetup:                string(scriptContentContainerd),
	}); err != nil {
		return nil, fmt.Errorf("failed rendering etc-setup hook script: %w", err)
	}
	return buf.Bytes(), nil
}

func (a *actuator) handleReconcileOSC(osc *extensionsv1alpha1.OperatingSystemConfig) ([]extensionsv1alpha1.Unit, []extensionsv1alpha1.File, *extensionsv1alpha1.InPlaceUpdatesStatus, error) {
	var (
		extensionUnits []extensionsv1alpha1.Unit
		extensionFiles []extensionsv1alpha1.File
		inPlaceUpdates *extensionsv1alpha1.InPlaceUpdatesStatus
	)

	extensionUnits = []extensionsv1alpha1.Unit{
		{
			Name: "containerd.service",
			DropIns: []extensionsv1alpha1.DropIn{
				{
					Name: "override.conf",
					Content: `[Service]
LimitMEMLOCK=67108864
LimitNOFILE=1048576`,
				},
			},
		},
	}

	if osc.Spec.InPlaceUpdates != nil {
		filePathOSUpdateScript := filepath.Join(gardenlinux.ScriptLocation, "inplace-update.sh")
		extensionFiles = append(extensionFiles, extensionsv1alpha1.File{
			Path: filePathOSUpdateScript,
			Content: extensionsv1alpha1.FileContent{
				Inline: &extensionsv1alpha1.FileContentInline{
					Data:     utils.EncodeBase64(scriptContentInPlaceUpdate),
					Encoding: "b64",
				},
			},
			Permissions: new(gardenlinux.ScriptPermissions),
		})

		hookScript, err := generateEtcSetupHookScript(osc.Spec.Units)
		if err != nil {
			return nil, nil, nil, err
		}
		extensionFiles = append(extensionFiles, extensionsv1alpha1.File{
			Path: gardenlinux.PathEtcSetupHook,
			Content: extensionsv1alpha1.FileContent{
				Inline: &extensionsv1alpha1.FileContentInline{
					Data:     utils.EncodeBase64(hookScript),
					Encoding: "b64",
				},
			},
			Permissions: new(gardenlinux.ScriptPermissions),
		})

		inPlaceUpdates = &extensionsv1alpha1.InPlaceUpdatesStatus{
			OSUpdate: &extensionsv1alpha1.OSUpdate{
				Command: filePathOSUpdateScript,
				Args:    []string{versionutils.Normalize(osc.Spec.InPlaceUpdates.OperatingSystemVersion)},
			},
		}
	}

	// TODO(ccwienk): Gate on an explicit replace-distrobundle signal from gardener core once the
	// corresponding field lands on OperatingSystemConfig together with the custom bundle delivery
	// (planned GEP; mirror of the internal short-term variant). Until then the script and unit are
	// always delivered but harmless: the unit defaults to disabled and its effect is idempotent.
	extensionFiles = append(extensionFiles, extensionsv1alpha1.File{
		Path: gardenlinux.PathRestrictTrustBundle,
		Content: extensionsv1alpha1.FileContent{
			Inline: &extensionsv1alpha1.FileContentInline{
				Data:     utils.EncodeBase64(scriptContentRestrictTrustBundle),
				Encoding: "b64",
			},
		},
		Permissions: new(gardenlinux.ScriptPermissions),
	})

	extensionUnits = append(extensionUnits, extensionsv1alpha1.Unit{
		Name:    "restrict-trust-bundle.service",
		Command: new(extensionsv1alpha1.CommandStart),
		Content: new(`[Unit]
Description=Replace distro trust bundle with gardener-delivered CA set
# Order after gardener core's updatecacerts.service: the script negates distro entries in
# /etc/ca-certificates.conf and re-runs update-ca-certificates against /var/lib/ca-certificates-local.
After=updatecacerts.service
[Service]
Type=oneshot
ExecStart=` + gardenlinux.PathRestrictTrustBundle + `
[Install]
WantedBy=multi-user.target`),
		FilePaths: []string{gardenlinux.PathRestrictTrustBundle},
	})

	return extensionUnits, extensionFiles, inPlaceUpdates, nil
}
