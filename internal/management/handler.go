// Package management is the HTTP API another program manages the accounts with.
// It has the same rules as the commands of mailboxd, because both only call the
// users service.
package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/mohamedboukari/bunmail-mailbox/internal/logx"
	"github.com/mohamedboukari/bunmail-mailbox/internal/users"
)

// PathPrefix is what every path of the API starts with.
const PathPrefix = "/api/v1/"

const (
	// maxBodyBytes is plenty for an address or the name of a device.
	maxBodyBytes = 4 << 10
	// requestTimeout is how long a request may work. BunMail may take 10 seconds
	// to revoke a key, and usually answers at once.
	requestTimeout = 25 * time.Second
	// writeTimeout replaces the limit of the listener, which is made for the
	// webhook. It leaves time to take back a key after requestTimeout.
	writeTimeout = 40 * time.Second
)

// Errors about the request itself.
var (
	errBody         = errors.New("the body is not the expected JSON")
	errBodyTooLarge = errors.New("the body is too large")
)

// failures are the errors a caller can do something about, and their answers.
// The caller gets the text of err itself, and never what is wrapped around it.
var failures = []struct {
	err    error
	status int
	code   string
}{
	{errBody, http.StatusBadRequest, "INVALID_BODY"},
	{errBodyTooLarge, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE"},
	{users.ErrBadAddress, http.StatusBadRequest, "INVALID_ADDRESS"},
	{users.ErrBadName, http.StatusBadRequest, "INVALID_NAME"},
	{users.ErrNotConfirmed, http.StatusBadRequest, "NOT_CONFIRMED"},
	{users.ErrNoUser, http.StatusNotFound, "USER_NOT_FOUND"},
	{users.ErrNoAppPassword, http.StatusNotFound, "DEVICE_NOT_FOUND"},
	{users.ErrUserExists, http.StatusConflict, "USER_EXISTS"},
	{users.ErrNameTaken, http.StatusConflict, "DEVICE_NAME_TAKEN"},
	{users.ErrUserDisabled, http.StatusConflict, "USER_DISABLED"},
	{users.ErrNoSendingKey, http.StatusBadGateway, "BUNMAIL_UNAVAILABLE"},
}

// Users is what the API needs from the users service.
type Users interface {
	List(ctx context.Context) ([]users.User, error)
	Create(ctx context.Context, address string) (users.User, error)
	DisableID(ctx context.Context, userID int64) (users.User, error)
	EnableID(ctx context.Context, userID int64) (users.User, error)
	DeleteID(ctx context.Context, userID int64, address string) error
	Devices(ctx context.Context, userID int64) ([]users.AppPassword, error)
	AddDevice(ctx context.Context, userID int64, name string) (users.Credentials, error)
	RevokeDevice(ctx context.Context, userID, deviceID int64) (users.User, error)
	RenewDevice(ctx context.Context, userID, deviceID int64) (users.Credentials, error)
}

// Handler answers the requests of the API.
type Handler struct {
	guard  *guard
	users  Users
	logger *slog.Logger
	mux    *http.ServeMux
}

// NewHandler returns the API for callers that know secret, which must not be
// empty.
func NewHandler(secret string, service Users, logger *slog.Logger) *Handler {
	h := &Handler{guard: newGuard(secret), users: service, logger: logger, mux: http.NewServeMux()}
	h.route("GET /api/v1/users", h.listUsers)
	h.route("POST /api/v1/users", h.createUser)
	h.route("POST /api/v1/users/{id}/disable", h.disableUser)
	h.route("POST /api/v1/users/{id}/enable", h.enableUser)
	h.route("DELETE /api/v1/users/{id}", h.deleteUser)
	h.route("GET /api/v1/users/{id}/devices", h.listDevices)
	h.route("POST /api/v1/users/{id}/devices", h.createDevice)
	h.route("DELETE /api/v1/users/{id}/devices/{deviceId}", h.revokeDevice)
	h.route("POST /api/v1/users/{id}/devices/{deviceId}/sending-key", h.renewDevice)
	return h
}

// ServeHTTP lets a request in when it carries the secret. Nothing else about it
// is looked at before that, not even whether the path exists.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Some answers hold passwords.
	w.Header().Set("Cache-Control", "no-store")

	result, wait := h.guard.check(callerOf(r), r.Header.Get("Authorization"))
	switch result {
	case accepted:
	case locked:
		// The lock was logged when it started.
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		h.answerError(ctx, w, http.StatusTooManyRequests, "TOO_MANY_ATTEMPTS", "too many wrong secrets, try again later")
		return
	case wrong, locks:
		h.logger.WarnContext(ctx, "management request without the right secret",
			"remote_addr", r.RemoteAddr, "locked", result == locks)
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.answerError(ctx, w, http.StatusUnauthorized, "UNAUTHORIZED", "the secret is missing or wrong")
		return
	}

	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		h.logger.WarnContext(ctx, "the answer to a slow management request may be cut off", "error", err)
	}
	h.mux.ServeHTTP(w, r)
}

// route adds one request of the API. What run returns is the answer.
func (h *Handler) route(pattern string, run func(r *http.Request) (status int, data any, err error)) {
	h.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		r = r.WithContext(ctx)
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

		status, data, err := run(r)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		h.answer(ctx, w, status, struct {
			Success bool `json:"success"`
			Data    any  `json:"data"`
		}{true, data})
	})
}

func (h *Handler) listUsers(r *http.Request) (status int, data any, err error) {
	list, err := h.users.List(r.Context())
	if err != nil {
		return 0, nil, err
	}
	// Never nil, which would be null in JSON.
	result := make([]userJSON, len(list))
	for i := range list {
		result[i] = toUserJSON(&list[i])
	}
	return http.StatusOK, result, nil
}

func (h *Handler) createUser(r *http.Request) (status int, data any, err error) {
	var body struct {
		Address string `json:"address"`
	}
	if err := readBody(r, &body); err != nil {
		return 0, nil, err
	}
	user, err := h.users.Create(r.Context(), body.Address)
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "user created", user.ID, user.Address)
	return http.StatusCreated, toUserJSON(&user), nil
}

func (h *Handler) disableUser(r *http.Request) (status int, data any, err error) {
	userID, err := pathID(r, "id", users.ErrNoUser)
	if err != nil {
		return 0, nil, err
	}
	user, err := h.users.DisableID(r.Context(), userID)
	pending, err := keyPending(err)
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "user disabled", user.ID, user.Address, "sending_key_pending", pending)
	return http.StatusOK, changeJSON{pending}, nil
}

func (h *Handler) enableUser(r *http.Request) (status int, data any, err error) {
	userID, err := pathID(r, "id", users.ErrNoUser)
	if err != nil {
		return 0, nil, err
	}
	user, err := h.users.EnableID(r.Context(), userID)
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "user enabled", user.ID, user.Address)
	return http.StatusOK, changeJSON{}, nil
}

func (h *Handler) deleteUser(r *http.Request) (status int, data any, err error) {
	userID, err := pathID(r, "id", users.ErrNoUser)
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		Address string `json:"address"`
	}
	if err := readBody(r, &body); err != nil {
		return 0, nil, err
	}
	pending, err := keyPending(h.users.DeleteID(r.Context(), userID, body.Address))
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "user deleted", userID, body.Address, "sending_key_pending", pending)
	return http.StatusOK, changeJSON{pending}, nil
}

func (h *Handler) listDevices(r *http.Request) (status int, data any, err error) {
	userID, err := pathID(r, "id", users.ErrNoUser)
	if err != nil {
		return 0, nil, err
	}
	list, err := h.users.Devices(r.Context(), userID)
	if err != nil {
		return 0, nil, err
	}
	result := make([]deviceJSON, len(list))
	for i := range list {
		result[i] = toDeviceJSON(&list[i])
	}
	return http.StatusOK, result, nil
}

func (h *Handler) createDevice(r *http.Request) (status int, data any, err error) {
	userID, err := pathID(r, "id", users.ErrNoUser)
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := readBody(r, &body); err != nil {
		return 0, nil, err
	}
	created, err := h.users.AddDevice(r.Context(), userID, body.Name)
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "device created", userID, created.Address, "device_id", created.Device.ID)
	return http.StatusCreated, newDeviceJSON{
		Device: toDeviceJSON(&created.Device),
		IMAP:   toLoginJSON(created.Address, created.AppPassword),
		SMTP:   toLoginJSON(users.SendingUserName, created.SendingKey),
	}, nil
}

func (h *Handler) revokeDevice(r *http.Request) (status int, data any, err error) {
	userID, deviceID, err := devicePath(r)
	if err != nil {
		return 0, nil, err
	}
	user, err := h.users.RevokeDevice(r.Context(), userID, deviceID)
	pending, err := keyPending(err)
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "device revoked", userID, user.Address, "device_id", deviceID, "sending_key_pending", pending)
	return http.StatusOK, changeJSON{pending}, nil
}

func (h *Handler) renewDevice(r *http.Request) (status int, data any, err error) {
	userID, deviceID, err := devicePath(r)
	if err != nil {
		return 0, nil, err
	}
	renewed, err := h.users.RenewDevice(r.Context(), userID, deviceID)
	pending, err := keyPending(err)
	if err != nil {
		return 0, nil, err
	}
	h.changed(r, "sending key renewed", userID, renewed.Address, "device_id", deviceID, "sending_key_pending", pending)
	return http.StatusOK, newKeyJSON{toLoginJSON(users.SendingUserName, renewed.SendingKey), changeJSON{pending}}, nil
}

// keyPending takes ErrKeyStillWorks out of err: the change itself was made, and
// the service logs why the key is still there when it tries again.
func keyPending(err error) (pending bool, failure error) {
	if errors.Is(err, users.ErrKeyStillWorks) {
		return true, nil
	}
	return false, err
}

// pathID reads an id from the path. What is no id belongs to nobody.
func pathID(r *http.Request, name string, notFound error) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, notFound
	}
	return id, nil
}

func devicePath(r *http.Request) (userID, deviceID int64, err error) {
	if userID, err = pathID(r, "id", users.ErrNoUser); err != nil {
		return 0, 0, err
	}
	deviceID, err = pathID(r, "deviceId", users.ErrNoAppPassword)
	return userID, deviceID, err
}

// readBody reads the JSON of a request, which route has limited in size.
func readBody(r *http.Request, into any) error {
	body, err := io.ReadAll(r.Body)
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return errBodyTooLarge
	}
	if err != nil {
		return fmt.Errorf("%w: read: %w", errBody, err)
	}
	// The cause is dropped: it can repeat a part of the body.
	if json.Unmarshal(body, into) != nil {
		return errBody
	}
	return nil
}

// changed logs a change, with the address shortened and never a password.
func (h *Handler) changed(r *http.Request, what string, userID int64, address string, more ...any) {
	h.logger.InfoContext(r.Context(), what, append([]any{
		"by", "management api", "remote_addr", r.RemoteAddr, "user_id", userID, "address", logx.RedactEmail(address),
	}, more...)...)
}

// fail answers a request that did not work, and logs why.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	for i := range failures {
		if known := &failures[i]; errors.Is(err, known.err) {
			h.logger.WarnContext(ctx, "management request refused",
				"route", r.Pattern, "status", known.status, "code", known.code, "remote_addr", r.RemoteAddr, "error", err)
			h.answerError(ctx, w, known.status, known.code, known.err.Error())
			return
		}
	}
	h.logger.ErrorContext(ctx, "management request failed", "route", r.Pattern, "remote_addr", r.RemoteAddr, "error", err)
	h.answerError(ctx, w, http.StatusInternalServerError, "INTERNAL_ERROR", "the request failed, the log of the service says why")
}

func (h *Handler) answerError(ctx context.Context, w http.ResponseWriter, status int, code, text string) {
	h.answer(ctx, w, status, struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Code    string `json:"code"`
	}{false, text, code})
}

func (h *Handler) answer(ctx context.Context, w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, err = w.Write(body)
	}
	if err != nil {
		// Matters after a device was created: nobody has seen its passwords.
		h.logger.WarnContext(ctx, "management answer not sent", "status", status, "error", err)
	}
}
