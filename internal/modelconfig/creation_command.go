package modelconfig

import (
	"errors"
	"path"
	"strconv"
	"strings"
)

// CreationCommandInput describes either an explicit command or a restricted
// existing command to use as a template. ModelPath is the path in both containers.
type CreationCommandInput struct {
	ModelPath           string
	Executable          string
	Settings            CommandSettings
	GPULayers           *int32
	DeviceEnvironment   []string
	TemplateCommand     string
	TemplateEnvironment []string
}

// CreationCommandReview excludes executable and model paths. The command itself
// remains private until it is incorporated into a protected proposal.
type CreationCommandReview struct {
	Options           []CreationOption `json:"options"`
	DeviceEnvironment []string         `json:"device_environment,omitempty"`
	command           string
}

type CreationOption struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// BuildCreationCommand does not inspect the artifact or execute the command.
// The template form copies only supported command options and device variables.
func BuildCreationCommand(input CreationCommandInput) (CreationCommandReview, error) {
	model, err := quoteModelPath(input.ModelPath)
	if err != nil {
		return CreationCommandReview{}, err
	}
	if input.TemplateCommand != "" {
		if input.Executable != "" || input.GPULayers != nil || hasCreationSettings(input.Settings) ||
			len(input.DeviceEnvironment) != 0 {
			return CreationCommandReview{}, errors.New("template and explicit command settings cannot be combined")
		}
		env, err := creationEnvironment(input.TemplateEnvironment)
		if err != nil {
			return CreationCommandReview{}, err
		}
		return creationTemplate(input.TemplateCommand, model, env)
	}
	if len(input.TemplateEnvironment) != 0 {
		return CreationCommandReview{}, errors.New("template environment requires a template command")
	}
	env, err := creationEnvironment(input.DeviceEnvironment)
	if err != nil {
		return CreationCommandReview{}, err
	}
	tokens, err := tokenizeCommand(input.Executable)
	if err != nil || len(tokens) != 1 || path.Base(tokens[0].text) != "llama-server" {
		return CreationCommandReview{}, errors.New("unsupported command executable")
	}
	command := input.Executable + " --port ${PORT} --model " + model
	options := []CreationOption{{Name: "port", Value: "${PORT}"}}
	command, options, err = applyExplicitSettings(command, options, input)
	if err != nil {
		return CreationCommandReview{}, err
	}
	return CreationCommandReview{Options: options, DeviceEnvironment: env, command: command}, nil
}

// errInvalidCreationSetting is the single fail-closed error for explicit
// settings that fall outside catalog policy. Values are never disclosed.
var errInvalidCreationSetting = errors.New("invalid explicit command setting")

// creationNumericSetting pairs one explicit numeric option with its flag,
// pointer value, and inclusive minimum.
type creationNumericSetting struct {
	name, flag string
	value      *int32
	minimum    int32
}

// creationNumericTable lists the explicit numeric settings in flag order.
func creationNumericTable(input CreationCommandInput) []creationNumericSetting {
	return []creationNumericSetting{
		{"context", "--ctx-size", input.Settings.ContextSize, 0},
		{"fit_context", "--fit-ctx", input.Settings.FitContext, 0},
		{"fit_target", "--fit-target", input.Settings.FitTarget, 0},
		{"cache_ram", "--cache-ram", input.Settings.CacheRAM, -1},
		{"gpu_layers", "--gpu-layers", input.GPULayers, -1},
	}
}

// addCreationNumbers appends each numeric setting at or above its minimum.
func addCreationNumbers(command string, options []CreationOption, input CreationCommandInput) (string, []CreationOption, error) {
	for _, setting := range creationNumericTable(input) {
		if setting.value == nil {
			continue
		}
		if *setting.value < setting.minimum {
			return "", nil, errInvalidCreationSetting
		}
		v := strconv.FormatInt(int64(*setting.value), 10)
		command += " " + setting.flag + " " + v
		options = append(options, CreationOption{Name: setting.name, Value: v})
	}
	return command, options, nil
}

// addCreationBatch appends batch and ubatch values within catalog policy
// bounds (batchSettingMin..batchSettingMax).
func addCreationBatch(command string, options []CreationOption, input CreationCommandInput) (string, []CreationOption, error) {
	for _, setting := range []struct {
		name, flag string
		value      *int32
	}{
		{"batch", "--batch-size", input.Settings.Batch},
		{"ubatch", "--ubatch-size", input.Settings.Ubatch},
	} {
		if setting.value == nil {
			continue
		}
		if *setting.value < batchSettingMin || *setting.value > batchSettingMax {
			return "", nil, errInvalidCreationSetting
		}
		v := strconv.FormatInt(int64(*setting.value), 10)
		command += " " + setting.flag + " " + v
		options = append(options, CreationOption{Name: setting.name, Value: v})
	}
	return command, options, nil
}

// addCreationParallel appends a parallel slot count of -1 (auto) or a
// positive count; 0 and values below -1 fail closed.
func addCreationParallel(command string, options []CreationOption, value *int32) (string, []CreationOption, error) {
	if value == nil {
		return command, options, nil
	}
	if *value != -1 && *value < 1 {
		return "", nil, errInvalidCreationSetting
	}
	v := strconv.FormatInt(int64(*value), 10)
	return command + " --parallel " + v, append(options, CreationOption{Name: "parallel", Value: v}), nil
}

// addCreationEnum appends one string-valued setting when its validator
// accepts the exact value.
func addCreationEnum(command string, options []CreationOption, name, flag string, value *string, valid func(string) bool) (string, []CreationOption, error) {
	if value == nil {
		return command, options, nil
	}
	if !valid(*value) {
		return "", nil, errInvalidCreationSetting
	}
	return command + " " + flag + " " + *value, append(options, CreationOption{Name: name, Value: *value}), nil
}

// addCreationGPUOffload appends the typed GPU offload setting, which is
// mutually exclusive with the legacy integer GPULayers field.
func addCreationGPUOffload(command string, options []CreationOption, input CreationCommandInput) (string, []CreationOption, error) {
	if input.Settings.GPUOffload == nil {
		return command, options, nil
	}
	if input.GPULayers != nil || !validGPUOffloadValue(*input.Settings.GPUOffload) {
		return "", nil, errInvalidCreationSetting
	}
	value := *input.Settings.GPUOffload
	return command + " --gpu-layers " + value, append(options, CreationOption{Name: "gpu_layers", Value: value}), nil
}

// addCreationFit appends the fit toggle as on/off without coercing other
// representations.
func addCreationFit(command string, options []CreationOption, value *bool) (string, []CreationOption, error) {
	if value == nil {
		return command, options, nil
	}
	symbol := "off"
	if *value {
		symbol = "on"
	}
	return command + " --fit " + symbol, append(options, CreationOption{Name: "fit", Value: symbol}), nil
}

// applyExplicitSettings appends supported numeric and fit settings to the
// command and options in a fixed order. Each helper validates one cohesive
// group; any invalid setting fails closed without leaking a partial command.
func applyExplicitSettings(command string, options []CreationOption, input CreationCommandInput) (string, []CreationOption, error) {
	var err error
	command, options, err = addCreationNumbers(command, options, input)
	if err != nil {
		return "", nil, err
	}
	command, options, err = addCreationBatch(command, options, input)
	if err != nil {
		return "", nil, err
	}
	command, options, err = addCreationParallel(command, options, input.Settings.Parallel)
	if err != nil {
		return "", nil, err
	}
	for _, setting := range []struct {
		name, flag string
		value      *string
		valid      func(string) bool
	}{
		{"flash_attn", "--flash-attn", input.Settings.FlashAttn, validFlashAttnValue},
		{"cache_type_k", "--cache-type-k", input.Settings.CacheTypeK, validCacheTypeValue},
		{"cache_type_v", "--cache-type-v", input.Settings.CacheTypeV, validCacheTypeValue},
	} {
		command, options, err = addCreationEnum(command, options, setting.name, setting.flag, setting.value, setting.valid)
		if err != nil {
			return "", nil, err
		}
	}
	command, options, err = addCreationGPUOffload(command, options, input)
	if err != nil {
		return "", nil, err
	}
	command, options, err = addCreationFit(command, options, input.Settings.Fit)
	if err != nil {
		return "", nil, err
	}
	return command, options, nil
}

func hasCreationSettings(s CommandSettings) bool {
	return s.ContextSize != nil || s.Fit != nil || s.FitContext != nil || s.FitTarget != nil ||
		s.CacheRAM != nil || s.Batch != nil || s.Ubatch != nil || s.Parallel != nil ||
		s.FlashAttn != nil || s.CacheTypeK != nil || s.CacheTypeV != nil || s.GPUOffload != nil
}

func quoteModelPath(model string) (string, error) {
	if !path.IsAbs(model) || path.Clean(model) != model || len(model) > 4096 ||
		!strings.EqualFold(path.Ext(model), ".gguf") {
		return "", errors.New("model path must be a clean absolute GGUF path")
	}
	for _, c := range model {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || strings.ContainsRune("/ ._+()-", c)) {
			return "", errors.New("unsupported model path characters")
		}
	}
	return "'" + model + "'", nil
}

// creationEnvironment validates and normalizes device environment entries.
func creationEnvironment(values []string) ([]string, error) {
	return validDeviceList(values)
}

// validDeviceList validates up to four unique device environment entries and
// returns them unchanged. Each entry must be a supported NAME=devices pair.
func validDeviceList(values []string) ([]string, error) {
	if len(values) > 4 {
		return nil, errors.New("unsupported device environment")
	}
	seen := make(map[string]bool)
	result := make([]string, 0, len(values))
	for _, value := range values {
		name, _, err := validDeviceEnvironmentEntry(value)
		if err != nil {
			return nil, errors.New("unsupported device environment")
		}
		if seen[name] {
			return nil, errors.New("unsupported device environment")
		}
		seen[name] = true
		result = append(result, value)
	}
	return result, nil
}

// validDeviceValues validates each device in a comma-separated list. "-1"
// means all devices and is accepted without further per-device checks.
func validDeviceValues(devices string) error {
	if devices == "-1" {
		return nil
	}
	for _, device := range strings.Split(devices, ",") {
		if device == "" {
			return errors.New("unsupported device environment")
		}
		for _, c := range device {
			if c < '0' || c > '9' {
				return errors.New("unsupported device environment")
			}
		}
	}
	return nil
}

// validDeviceEnvironmentEntry parses a single NAME=devices entry. It validates
// the allowed device variable name, the device list length, and that each
// device is a non-negative decimal identifier (or -1 for all devices).
func validDeviceEnvironmentEntry(value string) (name, devices string, err error) {
	name, devices, ok := strings.Cut(value, "=")
	if !ok {
		return "", "", errors.New("unsupported device environment")
	}
	switch name {
	case "CUDA_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "GGML_CUDA_VISIBLE_DEVICES":
	default:
		return "", "", errors.New("unsupported device environment")
	}
	if len(devices) > 256 {
		return "", "", errors.New("unsupported device environment")
	}
	if devices != "-1" {
		if err := validDeviceValues(devices); err != nil {
			return "", "", err
		}
	}
	return name, devices, nil
}

// creationTemplate orchestrates template command processing: it tokenizes the
// command, parses the supported options, then rewrites the model token with the
// requested model path.
func creationTemplate(command, model string, env []string) (CreationCommandReview, error) {
	tokens, err := tokenizeCommand(command)
	if err != nil || path.Base(tokens[0].text) != "llama-server" {
		return CreationCommandReview{}, errors.New("unsupported template command")
	}
	options, modelToken, seen, err := parseTemplateOptions(tokens)
	if err != nil {
		return CreationCommandReview{}, err
	}
	if !seen["model"] || !seen["port"] {
		return CreationCommandReview{}, errors.New("template requires a model and dynamic port")
	}
	rewritten := command[:modelToken.start] + model + command[modelToken.end:]
	if len(rewritten) > maxCommandBytes {
		return CreationCommandReview{}, errors.New("command exceeds size limit")
	}
	return CreationCommandReview{Options: options, DeviceEnvironment: env, command: rewritten}, nil
}

// parseTemplateOptions walks the command tokens after the executable and
// collects supported options. It rejects unknown or duplicate options and
// invalid values, and locates the model token for replacement.
func parseTemplateOptions(tokens []commandToken) ([]CreationOption, commandToken, map[string]bool, error) {
	seen := make(map[string]bool)
	var options []CreationOption
	var modelToken commandToken
	for i := 1; i < len(tokens); i++ {
		option, ok := commandOptions[tokens[i].text]
		if !ok || seen[option.name] {
			return nil, commandToken{}, nil, errors.New("unsupported or duplicate template option")
		}
		seen[option.name] = true
		if !option.hasValue {
			options = append(options, CreationOption{Name: option.name, Value: "enabled"})
			continue
		}
		i++
		if i >= len(tokens) || !validCreationValue(option.name, tokens[i].text) {
			return nil, commandToken{}, nil, errors.New("unsupported template option value")
		}
		if option.name == "model" {
			modelToken = tokens[i]
		} else {
			options = append(options, CreationOption{Name: option.name, Value: tokens[i].text})
		}
	}
	return options, modelToken, seen, nil
}

func validCreationValue(name, value string) bool {
	switch name {
	case "model":
		_, err := quoteModelPath(value)
		return err == nil
	case "port":
		return value == "${PORT}"
	case "context", "fit_context", "fit_target", "cache_ram", "fit", "batch", "ubatch", "parallel":
		return validateExistingSetting(name, value) == nil
	case "gpu_layers":
		return validGPUOffloadValue(value)
	case "log_level":
		n, err := strconv.ParseInt(value, 10, 32)
		return err == nil && n >= 0
	case "host":
		return value == "localhost" || value == "127.0.0.1" || value == "0.0.0.0"
	case "flash_attn":
		return validFlashAttnValue(value)
	case "cache_type_k", "cache_type_v":
		return validCacheTypeValue(value)
	}
	return false
}
