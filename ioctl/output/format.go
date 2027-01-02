// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package output

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// Format is the target of output-format flag
var Format string

// NonInteractive when set, interactive prompts return error instead of waiting for input.
// Automatically set when stdin is not a terminal, or via --non-interactive flag / IOCTL_NON_INTERACTIVE=1 env.
var NonInteractive bool

// Quiet when set, suppresses informational lines (e.g. "Blockchain Node: ...") and only outputs data.
var Quiet bool

// ErrorCode is the code of error
type ErrorCode int

const (
	// UndefinedError used when an error cat't be classified
	UndefinedError ErrorCode = iota
	// UpdateError used when an error occurs when running update command
	UpdateError
	// RuntimeError used when an error occurs in runtime
	RuntimeError
	// NetworkError used when an network error is happened
	NetworkError
	// APIError used when an API error is happened
	APIError
	// ValidationError used when validation is not passed
	ValidationError
	// SerializationError used when marshal or unmarshal meets error
	SerializationError
	// ReadFileError used when error occurs during reading a file
	ReadFileError
	// WriteFileError used when error occurs during writing a file
	WriteFileError
	// FlagError used when invalid flag is set
	FlagError
	// ConvertError used when fail to converting data
	ConvertError
	// CryptoError used when crypto error occurs
	CryptoError
	// AddressError used if an error is related to address
	AddressError
	// InputError used when error about input occurs
	InputError
	// KeystoreError used when an error related to keystore
	KeystoreError
	// ConfigError used when an error about config occurs
	ConfigError
	// InstantiationError used when an error during instantiation
	InstantiationError
	// CompilerError used when an error occurs when using the solidity compiler
	CompilerError
)

// MessageType marks the type of output message
type MessageType int

const (
	// Result represents the result of a command
	Result MessageType = iota
	// Confirmation represents request for confirmation
	Confirmation
	// Query represents request for answer of certain question
	Query
	// Error represents error occurred when running a command
	Error
	// Warn represents non-fatal mistake occurred when running a command
	Warn
)

var _messageTypeNames = map[MessageType]string{
	Result:       "result",
	Confirmation: "confirmation",
	Query:        "query",
	Error:        "error",
	Warn:         "warn",
}

// MarshalJSON marshals MessageType as a human-readable string
func (t MessageType) MarshalJSON() ([]byte, error) {
	if name, ok := _messageTypeNames[t]; ok {
		return json.Marshal(name)
	}
	return json.Marshal("unknown")
}

// Output is used for format output
type Output struct {
	MessageType            MessageType            `json:"messageType"`
	Message                Message                `json:"message"`
	MessageWithTranslation MessageWithTranslation `json:"messageWithTranslation,omitempty"`
}

// Message is the message part of output
type Message interface {
	String() string
}

// MessageWithTranslation is the message part of output supporting multi languages
type MessageWithTranslation interface {
	String(args ...string) string
}

// ConfirmationMessage is the struct of an Confirmation output
type ConfirmationMessage struct {
	Info    string   `json:"info"`
	Options []string `json:"options"`
}

func (m *ConfirmationMessage) String() string {
	if Format == "" {
		line := fmt.Sprintf("%s\nOptions:", m.Info)
		for _, option := range m.Options {
			line += " " + option
		}
		line += "\nQuit for anything else."
		return line
	}
	return FormatString(Confirmation, m)
}

// ErrorMessage is the struct of an Error output
type ErrorMessage struct {
	Code ErrorCode `json:"code"`
	Info string    `json:"info"`
}

func (m *ErrorMessage) String() string {
	if Format == "" {
		return fmt.Sprintf("%d, %s", m.Code, m.Info)
	}
	return FormatString(Error, m)
}

// Error implements error interface
func (m ErrorMessage) Error() string {
	return m.Info
}

// StringMessage is the Message for string
type StringMessage string

func (m StringMessage) String() string {
	if Format == "" {
		return string(m)
	}
	return FormatString(Result, m)
}

// Query prints query message
func (m StringMessage) Query() string {
	if Format == "" {
		return string(m)
	}
	return FormatString(Query, m)
}

// Warn prints warn message
func (m StringMessage) Warn() string {
	if Format == "" {
		return fmt.Sprintf("Warn: %s\n", string(m))
	}
	return FormatString(Warn, m)
}

// FormatString returns Output as string in certain format
func FormatString(t MessageType, m Message) string {
	out := Output{
		MessageType: t,
		Message:     m,
	}
	switch Format {
	default: // default is json
		return JSONString(out)
	}
}

// FormatStringWithTrans returns Output as string in certain format supporting multi languages
func FormatStringWithTrans(t MessageType, m MessageWithTranslation) string {
	out := Output{
		MessageType:            t,
		MessageWithTranslation: m,
	}
	switch Format {
	default: // default is json
		return JSONString(out)
	}
}

// JSONString returns json string for message
func JSONString(out interface{}) string {
	byteAsJSON, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		log.Panic(err)
	}
	return fmt.Sprint(string(byteAsJSON))
}

// NewError and returns golang error that contains Error Message
// ErrorCode can pass zero only when previous error is always a format error
// that contains non-zero error code. ErrorCode passes 0 means that I want to
// use previous error's code rather than override it.
// If there is no previous error, newInfo should not be empty.
func NewError(code ErrorCode, info string, pre error) error {
	if pre == nil {
		return ErrorMessage{Code: code, Info: info}
	}
	message, ok := pre.(ErrorMessage)
	if ok {
		if code != 0 {
			// override error code
			message.Code = code
		}
		if len(info) != 0 {
			message.Info = fmt.Sprintf("%s: %s", info, message.Info)
		}
	} else {
		message = ErrorMessage{Code: code, Info: fmt.Sprintf("%s: %s", info, pre.Error())}
	}
	return message
}

// Execute scopes the CLI's output settings to one Cobra invocation.
func Execute(root *cobra.Command) error {
	previous := activeRoot
	silent, usage := root.SilenceErrors, root.SilenceUsage
	activeRoot = root
	defer func() {
		activeRoot = previous
		root.SilenceErrors, root.SilenceUsage = silent, usage
	}()
	return root.Execute()
}

var activeRoot *cobra.Command

// PrintError emits a formatted error and preserves the command's failure status.
func PrintError(err error) error {
	if err == nil || Format == "" {
		return err
	}
	newErr := NewError(0, "", err)
	message := newErr.(ErrorMessage)
	if _, writeErr := fmt.Println(message.String()); writeErr != nil {
		return fmt.Errorf("%w (failed to write formatted error: %w)", err, writeErr)
	}
	// Cobra must still report errors that never reach PrintError, such as bad flags.
	if activeRoot != nil {
		activeRoot.SilenceErrors = true
		activeRoot.SilenceUsage = true
	}
	return err
}

// PrintResult prints result message in format
func PrintResult(result string) {
	message := StringMessage(result)
	fmt.Println(message.String())
}

// PrintQuery prints query message in format
func PrintQuery(query string) {
	message := StringMessage(query)
	fmt.Println(message.Query())
}

// PrintInfo prints an informational line (e.g. "Blockchain Node: ...") that is suppressed in quiet mode.
func PrintInfo(info string) {
	if !Quiet {
		fmt.Println(info)
	}
}

// RequireInteractive returns an error if non-interactive mode is set.
// Use this to guard interactive prompts (fmt.Scanf, etc.).
func RequireInteractive(prompt string) error {
	if NonInteractive {
		return fmt.Errorf("interactive input required (%s) but running in non-interactive mode; use flags to provide input", prompt)
	}
	return nil
}

// Confirm displays a confirmation prompt to stdout and waits for user to type "yes".
// In non-interactive mode it returns (false, error). If the user types anything
// other than "yes", it returns (false, nil). Only returns (true, nil) on "yes".
func Confirm(info string) (bool, error) {
	return ConfirmWithWriter(os.Stdout, info)
}

// ConfirmStderr displays a confirmation prompt to stderr and waits for user to
// type "yes". Use this for commands whose stdout is captured by scripts
// (e.g. AUTH=$(ioctl action sign-auth ...)).
func ConfirmStderr(info string) (bool, error) {
	return ConfirmWithWriter(os.Stderr, info)
}

// ConfirmWithWriter displays a confirmation prompt to w and waits for user to
// type "yes".
func ConfirmWithWriter(w io.Writer, info string) (bool, error) {
	if err := RequireInteractive("confirmation"); err != nil {
		return false, err
	}
	message := ConfirmationMessage{Info: info, Options: []string{"yes"}}
	fmt.Fprintln(w, message.String())
	var confirm string
	if _, err := fmt.Scanf("%s", &confirm); err != nil {
		return false, NewError(InputError, "failed to read confirmation", err)
	}
	if !strings.EqualFold(confirm, "yes") {
		fmt.Fprintln(w, StringMessage("quit").String())
		return false, nil
	}
	return true, nil
}
