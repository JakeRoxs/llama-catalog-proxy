// Package modelconfig provides narrowly scoped llama-swap configuration editing.
package modelconfig

import (
	"errors"
	"path"
	"strconv"
	"strings"
)

const maxCommandBytes = 32 << 10

// Catalog policy bounds for batch settings. Upstream llama.cpp enforces no
// range for --batch-size or --ubatch-size; these bounds are catalog policy,
// not upstream guarantees. Parallel accepts -1 (auto) or a positive slot
// count; upstream rejects 0.
const (
	batchSettingMin int32 = 1
	batchSettingMax int32 = 4096
)

// CommandSettings contains only supported llama-server options. Nil leaves an option unchanged.
type CommandSettings struct {
	ContextSize *int32  `json:"context_size,omitempty"`
	Fit         *bool   `json:"fit,omitempty"`
	FitContext  *int32  `json:"fit_context,omitempty"`
	FitTarget   *int32  `json:"fit_target,omitempty"`
	CacheRAM    *int32  `json:"cache_ram,omitempty"`
	Batch       *int32  `json:"batch,omitempty"`
	Ubatch      *int32  `json:"ubatch,omitempty"`
	Parallel    *int32  `json:"parallel,omitempty"`
	FlashAttn   *string `json:"flash_attn,omitempty"`
	CacheTypeK  *string `json:"cache_type_k,omitempty"`
	CacheTypeV  *string `json:"cache_type_v,omitempty"`
	GPUOffload  *string `json:"gpu_offload,omitempty"`
}

// SettingChange contains only the edited option and its typed, non-secret values.
type SettingChange struct {
	Setting string `json:"setting"`
	Before  string `json:"before"`
	After   string `json:"after"`
}

type commandToken struct {
	text       string
	start, end int
}

type commandOption struct {
	name     string
	hasValue bool
}

type parsedOption struct {
	name   string
	option commandToken
	value  commandToken
}

type commandReplacement struct {
	token commandToken
	value string
}

// parseStepResult is the outcome of parsing a single command token. ok indicates
// a parsed option to collect; next is the index of the next token to process.
type parseStepResult struct {
	option parsedOption
	ok     bool
	next   int
	err    error
}

// Short aliases mirror upstream llama.cpp common/arg.cpp registrations exactly:
// -np (--parallel, arg.cpp:2534 and :2545), -fa (--flash-attn, arg.cpp:1744),
// -ctk (--cache-type-k, arg.cpp:2427), -ctv (--cache-type-v, arg.cpp:2440).
var commandOptions = map[string]commandOption{
	"-c": {"context", true}, "--ctx-size": {"context", true},
	"-fit": {"fit", true}, "--fit": {"fit", true},
	"-fitc": {"fit_context", true}, "--fit-ctx": {"fit_context", true},
	"-fitt": {"fit_target", true}, "--fit-target": {"fit_target", true},
	"-cram": {"cache_ram", true}, "--cache-ram": {"cache_ram", true},
	"-b": {"batch", true}, "--batch-size": {"batch", true},
	"-ub": {"ubatch", true}, "--ubatch-size": {"ubatch", true},
	"--port": {"port", true}, "--host": {"host", true},
	"-np": {"parallel", true}, "--parallel": {"parallel", true},
	"-fa": {"flash_attn", true}, "--flash-attn": {"flash_attn", true},
	"-ctk": {"cache_type_k", true}, "--cache-type-k": {"cache_type_k", true},
	"-ctv": {"cache_type_v", true}, "--cache-type-v": {"cache_type_v", true},
	"-lv": {"log_level", true}, "-m": {"model", true}, "--model": {"model", true},
	"-ngl": {"gpu_layers", true}, "--gpu-layers": {"gpu_layers", true}, "--n-gpu-layers": {"gpu_layers", true},
	"--reasoning-preserve": {"reasoning_preserve", false},
}

// RewriteCommand changes supported options in a simple direct llama-server
// invocation. It does not execute commands or expose unmodified arguments as
// a preview. Unsupported forms fail closed.
func RewriteCommand(command string, settings CommandSettings) (string, error) {
	rewritten, _, err := rewriteCommand(command, settings)
	return rewritten, err
}

func rewriteCommand(command string, settings CommandSettings) (string, []SettingChange, error) {
	replacements, changes, err := planCommandRewrite(command, settings, nil)
	if err != nil {
		return "", nil, err
	}
	return applyCommandReplacements(command, replacements), changes, nil
}

func planCommandRewrite(command string, settings CommandSettings, editable func(commandToken, commandToken) bool) ([]commandReplacement, []SettingChange, error) {
	requested, err := requestedSettings(settings)
	if err != nil {
		return nil, nil, err
	}
	if len(requested) == 0 {
		return nil, nil, errors.New("at least one command setting is required")
	}
	options, err := parseCommand(command)
	if err != nil {
		return nil, nil, err
	}
	var replacements []commandReplacement
	var changes []SettingChange
	for _, option := range options {
		if value, ok := requested[option.name]; ok {
			replacement, change, err := applyRequestedOption(option, value, editable)
			if err != nil {
				return nil, nil, err
			}
			replacements = append(replacements, replacement)
			changes = append(changes, change)
			delete(requested, option.name)
		}
	}
	if len(requested) != 0 {
		return nil, nil, errors.New("requested option is absent from command")
	}
	return replacements, changes, nil
}

func requestedSettings(settings CommandSettings) (map[string]string, error) {
	requested := make(map[string]string)
	if err := requestedNumericSetting(requested, "context", settings.ContextSize, 0, "context size must be non-negative"); err != nil {
		return nil, err
	}
	if settings.Fit != nil {
		requested["fit"] = "off"
		if *settings.Fit {
			requested["fit"] = "on"
		}
	}
	if err := requestedNumericSetting(requested, "fit_context", settings.FitContext, 0, "fit context must be non-negative"); err != nil {
		return nil, err
	}
	if err := requestedNumericSetting(requested, "fit_target", settings.FitTarget, 0, "fit target must be non-negative"); err != nil {
		return nil, err
	}
	if err := requestedNumericSetting(requested, "cache_ram", settings.CacheRAM, -1, "cache RAM must be at least -1"); err != nil {
		return nil, err
	}
	if err := requestedBatchSetting(requested, "batch", settings.Batch); err != nil {
		return nil, err
	}
	if err := requestedBatchSetting(requested, "ubatch", settings.Ubatch); err != nil {
		return nil, err
	}
	if err := requestedParallelSetting(requested, settings.Parallel); err != nil {
		return nil, err
	}
	if err := requestedEnumSetting(requested, "flash_attn", settings.FlashAttn, validFlashAttnValue,
		"flash attention must be on, off, or auto"); err != nil {
		return nil, err
	}
	if err := requestedEnumSetting(requested, "cache_type_k", settings.CacheTypeK, validCacheTypeValue,
		"unsupported cache type"); err != nil {
		return nil, err
	}
	if err := requestedEnumSetting(requested, "cache_type_v", settings.CacheTypeV, validCacheTypeValue,
		"unsupported cache type"); err != nil {
		return nil, err
	}
	if err := requestedEnumSetting(requested, "gpu_layers", settings.GPUOffload, validGPUOffloadValue,
		"unsupported GPU offload setting"); err != nil {
		return nil, err
	}
	return requested, nil
}

// requestedEnumSetting records a string setting whose value must be one of
// the exact, case-sensitive members accepted by valid.
func requestedEnumSetting(requested map[string]string, key string, value *string, valid func(string) bool, errMsg string) error {
	if value == nil {
		return nil
	}
	if !valid(*value) {
		return errors.New(errMsg)
	}
	requested[key] = *value
	return nil
}

// validFlashAttnValue reports whether value is one of the supported
// --flash-attn modes, matched exactly and case-sensitively.
func validFlashAttnValue(value string) bool {
	return value == "on" || value == "off" || value == "auto"
}

// validCacheTypeValue reports whether value is one of the supported
// --cache-type-k/--cache-type-v quantization types, matched exactly and
// case-sensitively.
func validCacheTypeValue(value string) bool {
	switch value {
	case "f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1":
		return true
	}
	return false
}

// validGPUOffloadValue reports whether value is a supported GPU offload
// spelling: the symbolic auto or all, or an integer layer count of at least
// -1. Symbols are never coerced to integers.
func validGPUOffloadValue(value string) bool {
	if value == "auto" || value == "all" {
		return true
	}
	n, err := strconv.ParseInt(value, 10, 32)
	return err == nil && n >= -1
}

// requestedParallelSetting records a parallel slot count of -1 (auto) or a
// positive count. Upstream rejects 0; 0 and values below -1 fail closed here.
func requestedParallelSetting(requested map[string]string, value *int32) error {
	if value == nil {
		return nil
	}
	if *value != -1 && *value < 1 {
		return errors.New("parallel must be -1 or at least 1")
	}
	requested["parallel"] = strconv.FormatInt(int64(*value), 10)
	return nil
}

// requestedBatchSetting records a batch or ubatch value that satisfies the
// catalog policy range 1..4096. Upstream enforces no range; out-of-range
// values fail closed here.
func requestedBatchSetting(requested map[string]string, key string, value *int32) error {
	if value == nil {
		return nil
	}
	if *value < batchSettingMin || *value > batchSettingMax {
		return errors.New(key + " size must be between 1 and 4096")
	}
	requested[key] = strconv.FormatInt(int64(*value), 10)
	return nil
}

func requestedNumericSetting(requested map[string]string, key string, value *int32, minValue int32, errMsg string) error {
	if value == nil {
		return nil
	}
	if *value < minValue {
		return errors.New(errMsg)
	}
	requested[key] = strconv.FormatInt(int64(*value), 10)
	return nil
}

func applyRequestedOption(option parsedOption, value string, editable func(commandToken, commandToken) bool) (commandReplacement, SettingChange, error) {
	if editable != nil && !editable(option.option, option.value) {
		return commandReplacement{}, SettingChange{}, errors.New("requested setting is defined by a shared macro and cannot be changed per model")
	}
	if err := validateExistingSetting(option.name, option.value.text); err != nil {
		return commandReplacement{}, SettingChange{}, err
	}
	return commandReplacement{token: option.value, value: value}, SettingChange{Setting: option.name, Before: option.value.text, After: value}, nil
}

func applyCommandReplacements(command string, replacements []commandReplacement) string {
	var result strings.Builder
	last := 0
	for _, change := range replacements {
		result.WriteString(command[last:change.token.start])
		result.WriteString(change.value)
		last = change.token.end
	}
	result.WriteString(command[last:])
	return result.String()
}

func parseCommand(command string) ([]parsedOption, error) {
	tokens, err := tokenizeCommand(command)
	if err != nil {
		return nil, err
	}
	if path.Base(tokens[0].text) != "llama-server" {
		return nil, errors.New("unsupported command executable")
	}
	seen := make(map[string]bool)
	var options []parsedOption
	for i := 1; i < len(tokens); {
		step := parseNextToken(command, tokens, i, seen)
		if step.err != nil {
			return nil, step.err
		}
		if step.ok {
			options = append(options, step.option)
		}
		i = step.next
	}
	return options, nil
}

func parseNextToken(command string, tokens []commandToken, i int, seen map[string]bool) parseStepResult {
	optionToken := tokens[i]
	optionName, attachedValue, attached := strings.Cut(optionToken.text, "=")
	option, ok := commandOptions[optionName]
	if !ok {
		return parseUnknownOption(optionName, attachedValue, attached, tokens, i)
	}
	if seen[option.name] {
		return parseStepResult{next: i + 1, err: errors.New("duplicate command option")}
	}
	seen[option.name] = true
	if !attached && !option.hasValue {
		return parseStepResult{next: i + 1}
	}
	valueToken, next, err := resolveValueToken(optionName, option, attached, attachedValue, optionToken, tokens, i)
	if err != nil {
		return parseStepResult{next: next, err: err}
	}
	if err := validateResolvedValue(command, option, valueToken); err != nil {
		return parseStepResult{next: next, err: err}
	}
	return parseStepResult{option: parsedOption{name: option.name, option: optionToken, value: valueToken}, ok: true, next: next}
}

func parseUnknownOption(optionName string, attachedValue string, attached bool, tokens []commandToken, i int) parseStepResult {
	if !strings.HasPrefix(optionName, "-") || optionName == "-" || optionName == "--" || optionName == "-1" {
		return parseStepResult{next: i + 1, err: errors.New("unsupported command argument")}
	}
	if attached {
		return parseStepResult{next: i + 1}
	}
	next := i + 1
	if i+1 < len(tokens) {
		nextToken := tokens[i+1].text
		if isKnownCommandOption(nextToken) {
			return parseStepResult{next: i + 1, err: errors.New("ambiguous unknown command option value")}
		}
		if !strings.HasPrefix(nextToken, "-") || nextToken == "-1" {
			next = i + 2
		}
	}
	return parseStepResult{next: next}
}

func resolveValueToken(optionName string, option commandOption, attached bool, attachedValue string, optionToken commandToken, tokens []commandToken, i int) (commandToken, int, error) {
	if attached {
		if !option.hasValue || attachedValue == "" {
			return commandToken{}, i + 1, errors.New("invalid or missing command option value")
		}
		return commandToken{text: attachedValue, start: optionToken.start + len(optionName) + 1, end: optionToken.end}, i + 1, nil
	}
	next := i + 1
	if next >= len(tokens) || strings.HasPrefix(tokens[next].text, "-") && tokens[next].text != "-1" {
		return commandToken{}, next, errors.New("invalid or missing command option value")
	}
	return tokens[next], next + 1, nil
}

func validateResolvedValue(command string, option commandOption, valueToken commandToken) error {
	if valueToken.start < len(command) && command[valueToken.start] == '\'' && option.name != "model" {
		return errors.New("unsupported quoted command value")
	}
	if option.name == "gpu_layers" && !validCreationValue(option.name, valueToken.text) {
		return errors.New("unsupported GPU layer setting")
	}
	if valueToken.text == "${PORT}" && option.name != "port" {
		return errors.New("unsupported command expansion")
	}
	return nil
}

func isKnownCommandOption(token string) bool {
	name, _, _ := strings.Cut(token, "=")
	_, ok := commandOptions[name]
	return ok
}

func readCommandSettings(command string) (CommandSettings, error) {
	options, err := parseCommand(command)
	if err != nil {
		return CommandSettings{}, err
	}
	var result CommandSettings
	for _, option := range options {
		switch option.name {
		case "flash_attn", "cache_type_k", "cache_type_v":
			if err := validateExistingSetting(option.name, option.value.text); err != nil {
				return CommandSettings{}, err
			}
			value := option.value.text
			switch option.name {
			case "flash_attn":
				result.FlashAttn = &value
			case "cache_type_k":
				result.CacheTypeK = &value
			case "cache_type_v":
				result.CacheTypeV = &value
			}
		case "gpu_layers":
			if err := validateExistingSetting(option.name, option.value.text); err != nil {
				return CommandSettings{}, err
			}
			value := option.value.text
			result.GPUOffload = &value
		case "context", "fit_context", "fit_target", "cache_ram", "fit", "batch", "ubatch", "parallel":
			if err := validateExistingSetting(option.name, option.value.text); err != nil {
				return CommandSettings{}, err
			}
			if option.name == "fit" {
				value := option.value.text == "on"
				result.Fit = &value
				continue
			}
			n, err := strconv.ParseInt(option.value.text, 10, 32)
			if err != nil {
				return CommandSettings{}, errors.New("unsupported existing numeric setting")
			}
			value := int32(n)
			switch option.name {
			case "context":
				result.ContextSize = &value
			case "fit_context":
				result.FitContext = &value
			case "fit_target":
				result.FitTarget = &value
			case "cache_ram":
				result.CacheRAM = &value
			case "batch":
				result.Batch = &value
			case "ubatch":
				result.Ubatch = &value
			case "parallel":
				result.Parallel = &value
			}
		}
	}
	return result, nil
}

func safeQuotedCommandValue(value string) bool {
	if !path.IsAbs(value) || path.Clean(value) != value || len(value) > 4096 {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || strings.ContainsRune("/ ._+()-", rune(c))) {
			return false
		}
	}
	return true
}

// validateExistingSetting reports whether value is acceptable for the named
// existing setting. Recognized families dispatch to dedicated validators; all
// other names take the shared numeric path.
func validateExistingSetting(name, value string) error {
	switch name {
	case "fit":
		return validateExistingFitSetting(value)
	case "flash_attn":
		return validateExistingEnumSetting(value, validFlashAttnValue, "unsupported existing flash attention setting")
	case "cache_type_k", "cache_type_v":
		return validateExistingEnumSetting(value, validCacheTypeValue, "unsupported existing cache type setting")
	case "gpu_layers":
		return validateExistingEnumSetting(value, validGPUOffloadValue, "unsupported existing GPU offload setting")
	}
	return validateExistingNumericSetting(name, value)
}

func validateExistingFitSetting(value string) error {
	if value == "on" || value == "off" {
		return nil
	}
	return errors.New("unsupported existing fit setting")
}

// validateExistingEnumSetting accepts a string setting whose value must match
// one of the exact, case-sensitive members accepted by valid.
func validateExistingEnumSetting(value string, valid func(string) bool, errMsg string) error {
	if valid(value) {
		return nil
	}
	return errors.New(errMsg)
}

// validateExistingNumericSetting parses and range-checks numeric settings.
// cache_ram alone permits -1 (auto); parallel permits -1 or a positive slot
// count; batch and ubatch satisfy the catalog policy range.
func validateExistingNumericSetting(name, value string) error {
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return errors.New("unsupported existing numeric setting")
	}
	if name == "parallel" {
		if n != -1 && n < 1 {
			return errors.New("unsupported existing parallel setting")
		}
		return nil
	}
	if n < 0 && !(name == "cache_ram" && n == -1) {
		return errors.New("unsupported existing numeric setting")
	}
	if name == "batch" || name == "ubatch" {
		if n < int64(batchSettingMin) || n > int64(batchSettingMax) {
			return errors.New("unsupported existing batch setting")
		}
	}
	return nil
}

func tokenizeCommand(command string) ([]commandToken, error) {
	if len(command) == 0 || len(command) > maxCommandBytes {
		return nil, errors.New("invalid command length")
	}
	var tokens []commandToken
	for i := 0; i < len(command); {
		if command[i] == ' ' || command[i] == '\t' || command[i] == '\r' || command[i] == '\n' {
			i++
			continue
		}
		start := i
		var word string
		if command[i] == '\'' {
			var err error
			word, i, err = tokenizeQuoted(command, i)
			if err != nil {
				return nil, err
			}
		} else {
			word, i = tokenizeWord(command, i)
			if word != "${PORT}" {
				if err := validateWord(word); err != nil {
					return nil, err
				}
			}
		}
		tokens = append(tokens, commandToken{text: word, start: start, end: i})
		if len(tokens) > 128 {
			return nil, errors.New("too many command arguments")
		}
	}
	if len(tokens) == 0 {
		return nil, errors.New("empty command")
	}
	return tokens, nil
}

func tokenizeQuoted(command string, i int) (string, int, error) {
	i++
	end := strings.IndexByte(command[i:], '\'')
	if end < 0 {
		return "", i, errors.New("unsupported command quoting")
	}
	word := command[i : i+end]
	i += end + 1
	if i < len(command) && command[i] != ' ' && command[i] != '\t' && command[i] != '\r' && command[i] != '\n' {
		return "", i, errors.New("unsupported command quoting")
	}
	if !safeQuotedCommandValue(word) {
		return "", i, errors.New("unsupported quoted command value")
	}
	return word, i, nil
}

func tokenizeWord(command string, i int) (string, int) {
	start := i
	for i < len(command) && command[i] != ' ' && command[i] != '\t' && command[i] != '\r' && command[i] != '\n' {
		i++
	}
	return command[start:i], i
}

func validateWord(word string) error {
	for j := range len(word) {
		c := word[j]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || strings.ContainsRune("/._,:+-=", rune(c))) {
			return errors.New("unsupported command character")
		}
	}
	return nil
}
