// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

const (
	_maxContractShareFrameBytes = 16 << 20 // 16 MiB
	_sessionTokenBytes          = 32
)

var (
	_iotexIDE             string
	_allowUnauthenticated bool
	_fileList             []string
	_givenPath            string

	_addr = flag.String("_addr", "localhost:65520", "http service _address")

	_upgrade = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			return origin != "" && _iotexIDE == origin
		},
	}
)

// Multi-language support
var (
	_contractShareCmdUses = map[config.Language]string{
		config.English: "share LOCAL_FOLDER_PATH [--iotex-ide YOUR_IOTEX_IDE_URL_INSTANCE]",
		config.Chinese: "share 本地文件路径 [--iotex-ide 你的IOTEX_IDE的URL]",
	}
	_contractShareCmdShorts = map[config.Language]string{
		config.English: "share a folder from your local computer to the IoTex smart contract dev.(default to https://ide.iotex.io)",
		config.Chinese: "share 将本地文件夹内容分享到IoTex在线智能合约IDE(默认为https://ide.iotex.io)",
	}
	_flagIoTexIDEUrlUsage = map[config.Language]string{
		config.English: "set your IoTeX IDE url instance",
		config.Chinese: "设置自定义IoTeX IDE Url",
	}
	_flagAllowUnauthenticatedUsage = map[config.Language]string{
		config.English: "allow unauthenticated local WebSocket connections (unsafe; for legacy IDE clients that cannot send a session token)",
		config.Chinese: "允许未认证的本地WebSocket连接(不安全；仅用于无法发送会话令牌的旧版IDE客户端)",
	}
)

// _contractShareCmd represents the contract share command
var _contractShareCmd = &cobra.Command{
	Use:   config.TranslateInLang(_contractShareCmdUses, config.UILanguage),
	Short: config.TranslateInLang(_contractShareCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := share(args)
		return output.PrintError(err)
	},
}

func init() {
	_contractShareCmd.Flags().StringVar(&_iotexIDE, "iotex-ide", "https://ide.iotex.io", config.TranslateInLang(_flagIoTexIDEUrlUsage, config.UILanguage))
	_contractShareCmd.Flags().BoolVar(&_allowUnauthenticated, "allow-unauthenticated", false, config.TranslateInLang(_flagAllowUnauthenticatedUsage, config.UILanguage))
}

type requestMessage struct {
	ID      string        `json:"id"`
	Action  string        `json:"action"`
	Key     string        `json:"key"`
	Payload []interface{} `json:"payload"`
}

type responseMessage struct {
	ID      string      `json:"id"`
	Action  string      `json:"action"`
	Key     string      `json:"key"`
	Payload interface{} `json:"payload"`
	Error   string      `json:"error,omitempty"`
}

func sendErrorResponse(conn *websocket.Conn, resp responseMessage, errMsg string) {
	resp.Error = errMsg
	if resp.Key == "rename" {
		resp.Payload = false
	}
	if err := conn.WriteJSON(&resp); err != nil {
		log.Println("send error response: ", err)
	}
}

func isDir(path string) bool {
	s, err := os.Stat(path)
	if err != nil {
		return false
	}
	return s.IsDir()
}

func isReadOnly(path string) bool {
	file, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY, 0600)
	if err != nil {
		if os.IsPermission(err) {
			log.Println("Error: Write permission denied.")
		}
		if os.IsNotExist(err) {
			log.Println("Error: File doesn't exist.")
		}
		return true
	}
	if err = file.Close(); err != nil {
		log.Printf("failed to close file: %v", err)
	}
	return false
}

func isExist(path string) bool {
	_, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func renameSync(oldPath, newPath string) (bool, error) {
	fi, err := os.Lstat(oldPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing to rename symbolic link %q", oldPath)
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		log.Println("Rename file failed: ", err)
		return false, nil
	}
	return true, nil
}

func rename(oldPath string, newPath string, c chan bool) {
	ok, err := renameSync(oldPath, newPath)
	if err != nil {
		log.Println("Rename file rejected: ", err)
		c <- false
		return
	}
	c <- ok
}

func generateSessionToken() (string, error) {
	b := make([]byte, _sessionTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func validateSessionToken(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	provided := r.URL.Query().Get("token")
	if provided == "" {
		provided = r.Header.Get("X-IoTeX-Token")
	}
	if provided == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			provided = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

type shareHandler struct {
	baseDir              string
	token                string
	allowUnauthenticated bool
	fileList             []string
	fsMu                 sync.Mutex
}

func newShareHandler(baseDir, token string, fileList []string, allowUnauthenticated bool) *shareHandler {
	return &shareHandler{
		baseDir:              baseDir,
		token:                token,
		allowUnauthenticated: allowUnauthenticated,
		fileList:             fileList,
	}
}

func (h *shareHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if !h.allowUnauthenticated && !validateSessionToken(request, h.token) {
		http.Error(writer, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := _upgrade.Upgrade(writer, request, nil)
	if err != nil {
		log.Println("websocket error:", err)
		return
	}
	defer conn.Close()
	conn.SetReadLimit(_maxContractShareFrameBytes)

	for {
		var req requestMessage
		var response responseMessage

		if err := conn.ReadJSON(&req); err != nil {
			log.Println("read json error: ", err)
			return
		}
		response.ID = req.ID
		response.Action = "response"
		response.Key = req.Key

		switch req.Key {
		case "handshake":
			response.Payload = nil
			if err := conn.WriteJSON(&response); err != nil {
				log.Println("send handshake response", err)
			}
		case "list":
			h.handleList(conn, response)
		case "get":
			h.handleGet(conn, req.Payload, response)
		case "rename":
			h.handleRename(conn, req.Payload, response)
		case "set":
			h.handleSet(conn, req.Payload, response)
		default:
			log.Printf("Don't support this IDE yet. Can not handle websocket method: %s\n", easpcapeString(req.Key))
		}
	}
}

func (h *shareHandler) handleList(conn *websocket.Conn, response responseMessage) {
	h.fsMu.Lock()
	payload := make(map[string]bool)
	for _, ele := range h.fileList {
		safePath, err := safeJoinPath(h.baseDir, ele)
		if err != nil {
			continue
		}
		payload[ele] = isReadOnly(safePath)
	}
	h.fsMu.Unlock()

	response.Payload = payload
	if err := conn.WriteJSON(&response); err != nil {
		log.Println("send list response", err)
	}
}

func (h *shareHandler) handleGet(conn *websocket.Conn, rawPayload []interface{}, response responseMessage) {
	getPayload, ok := extractPayloadMap(rawPayload)
	if !ok {
		log.Println("invalid get payload")
		sendErrorResponse(conn, response, "invalid get payload")
		return
	}
	rawPath, ok := extractStringField(getPayload, "path")
	if !ok {
		log.Println("invalid get payload path")
		sendErrorResponse(conn, response, "invalid get payload path")
		return
	}

	h.fsMu.Lock()
	getPayloadPath, err := safeJoinPath(h.baseDir, rawPath)
	var upload []byte
	var readOnly bool
	if err == nil {
		upload, err = os.ReadFile(filepath.Clean(getPayloadPath))
		if err == nil {
			readOnly = isReadOnly(getPayloadPath)
		}
	}
	h.fsMu.Unlock()

	if err != nil {
		log.Println("get file failed: ", err)
		sendErrorResponse(conn, response, err.Error())
		return
	}
	response.Payload = map[string]interface{}{
		"content":  string(upload),
		"readonly": readOnly,
	}
	if err := conn.WriteJSON(&response); err != nil {
		log.Println("send get response: ", err)
		return
	}
	log.Printf("share: %s\n", easpcapeString(getPayloadPath))
}

func (h *shareHandler) handleRename(conn *websocket.Conn, rawPayload []interface{}, response responseMessage) {
	renamePayload, ok := extractPayloadMap(rawPayload)
	if !ok {
		log.Println("invalid rename payload")
		sendErrorResponse(conn, response, "invalid rename payload")
		return
	}
	rawOldPath, ok := extractStringField(renamePayload, "oldPath")
	if !ok {
		log.Println("invalid rename oldPath")
		sendErrorResponse(conn, response, "invalid rename oldPath")
		return
	}
	rawNewPath, ok := extractStringField(renamePayload, "newPath")
	if !ok {
		log.Println("invalid rename newPath")
		sendErrorResponse(conn, response, "invalid rename newPath")
		return
	}

	h.fsMu.Lock()
	oldRenamePath, err := safeJoinParentPath(h.baseDir, rawOldPath)
	var newRenamePath string
	var renamed bool
	if err == nil {
		newRenamePath, err = safeJoinRenameDestPath(h.baseDir, rawNewPath)
	}
	if err == nil {
		renamed, err = renameSync(oldRenamePath, newRenamePath)
	}
	h.fsMu.Unlock()

	if err != nil {
		log.Println("rename rejected: ", err)
		sendErrorResponse(conn, response, err.Error())
		return
	}
	response.Payload = renamed
	if err := conn.WriteJSON(&response); err != nil {
		log.Println("send rename response: ", err)
		return
	}
	log.Printf("rename: %s to %s\n", easpcapeString(oldRenamePath), easpcapeString(newRenamePath))
}

func (h *shareHandler) handleSet(conn *websocket.Conn, rawPayload []interface{}, response responseMessage) {
	setPayload, ok := extractPayloadMap(rawPayload)
	if !ok {
		log.Println("invalid set payload")
		sendErrorResponse(conn, response, "invalid set payload")
		return
	}
	content, ok := extractStringField(setPayload, "content")
	if !ok {
		log.Println("invalid set content")
		sendErrorResponse(conn, response, "invalid set content")
		return
	}
	rawSetPath, ok := extractStringField(setPayload, "path")
	if !ok {
		log.Println("invalid set path")
		sendErrorResponse(conn, response, "invalid set path")
		return
	}

	h.fsMu.Lock()
	setPath, err := safeJoinPath(h.baseDir, rawSetPath)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(setPath), 0750)
	}
	if err == nil {
		err = os.WriteFile(setPath, []byte(content), 0600)
	}
	h.fsMu.Unlock()

	if err != nil {
		log.Println("set file failed: ", err)
		sendErrorResponse(conn, response, err.Error())
		return
	}
	if err := conn.WriteJSON(&response); err != nil {
		log.Println("send set response: ", err)
		return
	}
	log.Printf("set: %s\n", easpcapeString(setPath))
}

func extractPayloadMap(payload []interface{}) (map[string]interface{}, bool) {
	if len(payload) == 0 {
		return nil, false
	}
	m, ok := payload[0].(map[string]interface{})
	return m, ok
}

func extractStringField(m map[string]interface{}, key string) (string, bool) {
	v, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func share(args []string) error {
	_givenPath = filepath.Clean(args[0])
	if len(_givenPath) == 0 {
		return output.NewError(output.ReadFileError, "failed to get directory", nil)
	}

	if !isDir(_givenPath) {
		return output.NewError(output.InputError, "given file rather than directory", nil)
	}

	if len(_iotexIDE) == 0 {
		return output.NewError(output.FlagError, "failed to get IoTeX ide url instance", nil)
	}

	resolvedBase, err := filepath.EvalSymlinks(_givenPath)
	if err != nil {
		return output.NewError(output.ReadFileError, "failed to resolve base directory", err)
	}
	resolvedBase, err = filepath.Abs(resolvedBase)
	if err != nil {
		return output.NewError(output.ReadFileError, "failed to get absolute base directory", err)
	}
	_givenPath = resolvedBase
	_fileList = nil

	if err := filepath.Walk(_givenPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path != _givenPath && info.IsDir() && strings.HasPrefix(info.Name(), ".") {
			return filepath.SkipDir
		}
		if !info.IsDir() {
			relPath, err := filepath.Rel(_givenPath, path)
			if err != nil {
				return err
			}
			if !hasDotComponent(relPath) {
				_fileList = append(_fileList, relPath)
			}
		}
		return nil
	}); err != nil {
		return output.NewError(output.ReadFileError, "failed to walk directory", err)
	}

	var sessionToken string
	if _allowUnauthenticated {
		log.Printf("WARNING: --allow-unauthenticated is enabled; any local client or page matching Origin %s can read, write, and rename files under %s without a session token", _iotexIDE, _givenPath)
		log.Printf("Listening on %s (authentication disabled), Please open your IDE ( %s ) to connect to local files", *_addr, _iotexIDE)
	} else {
		sessionToken, err = generateSessionToken()
		if err != nil {
			return output.NewError(output.CryptoError, "failed to generate session token", err)
		}
		log.Printf("Listening on %s (session token: %s). Authenticate with ws://%s/?token=%s, header X-IoTeX-Token: %s, or header Authorization: Bearer %s. Please open your IDE ( %s ) to connect to local files (pass --allow-unauthenticated for legacy IDE clients that cannot send a token).",
			*_addr, sessionToken, *_addr, sessionToken, sessionToken, sessionToken, _iotexIDE)
	}

	mux := http.NewServeMux()
	mux.Handle("/", newShareHandler(_givenPath, sessionToken, _fileList, _allowUnauthenticated))

	srv := &http.Server{
		Addr:              *_addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())

	return nil
}

func easpcapeString(str string) string {
	escaped := strings.Replace(str, "\n", "", -1)
	return strings.Replace(escaped, "\r", "", -1)
}

func cleanPath(path string) (string, error) {
	path = filepath.Clean(filepath.Join("/", path))
	real, err := filepath.Rel("/", path)
	if err != nil {
		return "", err
	}
	return real, nil
}

func hasDotComponent(rel string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func rejectDotComponents(rel, userPath string, allowSelf bool) error {
	if allowSelf && rel == "." {
		return nil
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("path %q accesses disallowed hidden component %q", userPath, seg)
		}
	}
	return nil
}

// safeJoinPath joins baseDir with a user-supplied relative path, resolving
// symlinks along both baseDir and the deepest existing ancestor of the target,
// and rejects any path that escapes baseDir or accesses any dot-prefixed component.
func safeJoinPath(baseDir, userPath string) (string, error) {
	rel, err := cleanPath(userPath)
	if err != nil {
		return "", err
	}
	if err := rejectDotComponents(rel, userPath, false); err != nil {
		return "", err
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	resolvedBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", err
	}

	candidate := filepath.Join(resolvedBase, rel)
	resolvedTarget, err := resolvePathWithSymlinks(candidate)
	if err != nil {
		return "", err
	}

	relToBase, err := filepath.Rel(resolvedBase, resolvedTarget)
	if err != nil {
		return "", err
	}
	if relToBase == ".." || strings.HasPrefix(relToBase, ".."+string(filepath.Separator)) || filepath.IsAbs(relToBase) {
		return "", fmt.Errorf("path %q escapes shared directory", userPath)
	}
	if err := rejectDotComponents(relToBase, userPath, false); err != nil {
		return "", err
	}
	return resolvedTarget, nil
}

// safeJoinParentPath joins baseDir with userPath while resolving symlinks ONLY
// for baseDir and the parent directory of userPath (not the final path element),
// rejecting any path that escapes baseDir or accesses any dot-prefixed component.
func safeJoinParentPath(baseDir, userPath string) (string, error) {
	rel, err := cleanPath(userPath)
	if err != nil {
		return "", err
	}
	if rel == "" || rel == "." || rel == ".." {
		return "", fmt.Errorf("invalid path %q", userPath)
	}
	if err := rejectDotComponents(rel, userPath, false); err != nil {
		return "", err
	}
	baseName := filepath.Base(rel)
	if baseName == "" || baseName == "." || baseName == ".." {
		return "", fmt.Errorf("invalid path %q", userPath)
	}

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	resolvedBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", err
	}

	parentCandidate := filepath.Join(resolvedBase, filepath.Dir(rel))
	resolvedParent, err := resolvePathWithSymlinks(parentCandidate)
	if err != nil {
		return "", err
	}
	relParent, err := filepath.Rel(resolvedBase, resolvedParent)
	if err != nil {
		return "", err
	}
	if relParent == ".." || strings.HasPrefix(relParent, ".."+string(filepath.Separator)) || filepath.IsAbs(relParent) {
		return "", fmt.Errorf("path %q escapes shared directory", userPath)
	}
	if err := rejectDotComponents(relParent, userPath, true); err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, baseName), nil
}

// safeJoinRenameDestPath validates a rename destination: its parent must reside
// inside baseDir and, if the destination already exists as a symlink, that
// symlink must not point outside baseDir.
func safeJoinRenameDestPath(baseDir, userPath string) (string, error) {
	destPath, err := safeJoinParentPath(baseDir, userPath)
	if err != nil {
		return "", err
	}
	if fi, err := os.Lstat(destPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if _, err := safeJoinPath(baseDir, userPath); err != nil {
			return "", err
		}
	}
	return destPath, nil
}

const _maxSymlinkHops = 40

// resolvePathWithSymlinks resolves symlinks for target if it exists, or for its
// deepest existing ancestor (including any dangling symlinks along the path)
// when target or intermediate dirs do not yet exist.
func resolvePathWithSymlinks(target string) (string, error) {
	return resolvePathWithSymlinksDepth(target, 0)
}

func resolvePathWithSymlinksDepth(target string, depth int) (string, error) {
	if depth > _maxSymlinkHops {
		return "", fmt.Errorf("too many levels of symbolic links resolving %q", target)
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		return resolved, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	var tail []string
	cur := target
	for {
		if fi, err := os.Lstat(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(cur)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(cur), linkTarget)
			}
			next := linkTarget
			for i := len(tail) - 1; i >= 0; i-- {
				next = filepath.Join(next, tail[i])
			}
			return resolvePathWithSymlinksDepth(filepath.Clean(next), depth+1)
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("cannot resolve ancestor for %q", target)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
	}
}
