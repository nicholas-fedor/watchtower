package settings

import (
	"strconv"

	containerClient "github.com/nicholas-fedor/watchtower/internal/container/client"
	containerImage "github.com/nicholas-fedor/watchtower/internal/container/image"
)

// ClientOptions builds container.ClientOptions from the resolved Config.
//
// Parameters:
//   - none (receiver Config).
//
// Returns:
//   - container.ClientOptions: Options for container.NewClient.
func (c Config) ClientOptions() containerClient.ClientOptions {
	return containerClient.ClientOptions{
		Docker:                  c.Docker,
		OrchestratorEnv:         c.orchestratorEnvironment(),
		IncludeStopped:          c.Client.IncludeStopped,
		LabelPrecedence:         c.Update.LabelPrecedence,
		IncludeRestarting:       c.Client.IncludeRestarting,
		RemoveVolumes:           c.Client.RemoveVolumes,
		DisableMemorySwappiness: c.Compatibility.DisableMemorySwappiness,
		CPUCopyMode:             c.Compatibility.CPUCopyMode,
		WarnOnHeadFailed:        containerImage.WarningStrategy(c.Client.WarnOnHeadFailure),
	}
}

// orchestratorEnvironment returns the resolved configuration options that an
// ephemeral self-update orchestrator inherits, as the environment variables
// its own settings read.
//
// Each option goes under the first environment key of its flag. The list skips
// empty values. It also skips a presence key such as NO_COLOR while its option
// is off, because any value of that key turns the option on. The Docker
// connection is not listed, because the orchestrator also needs it for its
// mounts and receives it as Docker settings.
//
// Returns:
//   - []string: The variables in KEY=value form.
func (c Config) orchestratorEnvironment() []string {
	options := []struct{ flag, value string }{
		{flag: "remove-volumes", value: strconv.FormatBool(c.Client.RemoveVolumes)},
		{flag: "cpu-copy-mode", value: c.Compatibility.CPUCopyMode},
		{flag: "disable-memory-swappiness", value: strconv.FormatBool(c.Compatibility.DisableMemorySwappiness)},
		// The level already includes the debug and trace options.
		{flag: "log-level", value: c.Logging.Level},
		{flag: "log-format", value: c.Logging.Format},
		{flag: "no-color", value: strconv.FormatBool(c.Logging.NoColor)},
	}

	env := make([]string, 0, len(options))

	for _, option := range options {
		flagSpec, _ := specNamed(option.flag)
		if len(flagSpec.EnvKeys) == 0 || option.value == "" {
			continue
		}

		key := flagSpec.EnvKeys[0]

		if isPresenceEnvKey(key) {
			if option.value != "true" {
				continue
			}

			option.value = "1"
		}

		env = append(env, key+"="+option.value)
	}

	return env
}
