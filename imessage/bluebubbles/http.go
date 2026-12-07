package bluebubbles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strings"

	"go.mau.fi/mautrix-imessage/imessage"
)

type httpClientKind int

const (
	clientDefault httpClientKind = iota
	clientProbe
	clientSend
	clientMedia
)

func (bb *blueBubbles) getHTTPClient(kind httpClientKind) *http.Client {
	switch kind {
	case clientProbe:
		if bb.probeHTTPClient != nil {
			return bb.probeHTTPClient
		}
		return &http.Client{Timeout: defaultProbeHTTPTimeout}
	case clientSend:
		if bb.sendHTTPClient != nil {
			return bb.sendHTTPClient
		}
		return &http.Client{Timeout: defaultSendHTTPTimeout}
	case clientMedia:
		if bb.mediaHTTPClient != nil {
			return bb.mediaHTTPClient
		}
		return &http.Client{Timeout: defaultMediaHTTPTimeout}
	case clientDefault:
		fallthrough
	default:
		if bb.httpClient != nil {
			return bb.httpClient
		}
		return &http.Client{Timeout: defaultHTTPTimeout}
	}
}

func (bb *blueBubbles) apiProbeGet(path string, queryParams map[string]string, target interface{}) error {
	reqURL, err := bb.apiURL(path, queryParams)
	if err != nil {
		return bb.sanitizeError(err)
	}
	req, err := http.NewRequestWithContext(bb.context(), http.MethodGet, reqURL, nil)
	if err != nil {
		return bb.sanitizeError(err)
	}
	response, err := bb.getHTTPClient(clientProbe).Do(req)
	if err != nil {
		return bb.sanitizeError(err)
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return bb.sanitizeError(err)
	}
	if err := checkHTTPStatus(http.MethodGet, path, response, responseBody); err != nil {
		return bb.sanitizeError(err)
	}
	if target != nil {
		if err := json.Unmarshal(responseBody, target); err != nil {
			return err
		}
	}
	return nil
}

type formFile struct {
	Filename string
	Data     []byte
}

func (bb *blueBubbles) joinBasePath(basePath, relPath string) string {
	base := strings.TrimRight(basePath, "/")
	rel := strings.TrimLeft(relPath, "/")
	if base == "" {
		return "/" + rel
	}
	return base + "/" + rel
}

func (bb *blueBubbles) apiURL(path string, queryParams map[string]string) (string, error) {
	rawURL := strings.TrimSpace(bb.bridge.GetConnectorConfig().BlueBubblesURL)
	if rawURL == "" {
		return "", errors.New("bluebubbles_url is not configured")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		bb.log.Error().Err(err).Msg("Error parsing BlueBubbles URL")
		return "", fmt.Errorf("invalid bluebubbles_url: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return "", fmt.Errorf("unsupported bluebubbles_url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("invalid bluebubbles_url: missing host")
	}

	u.Path = bb.joinBasePath(u.Path, path)

	q := u.Query()
	q.Set("password", bb.bridge.GetConnectorConfig().BlueBubblesPassword)

	for key, value := range queryParams {
		q.Add(key, value)
	}

	u.RawQuery = q.Encode()

	return u.String(), nil
}

type HTTPStatusError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("BlueBubbles %s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.cause }

func (e *redactedError) Timeout() bool { return isTimeoutError(e.cause) }

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func redactSecret(s, secret string) string {
	if s == "" || secret == "" {
		return s
	}
	s = strings.ReplaceAll(s, secret, "REDACTED")
	if escaped := url.QueryEscape(secret); escaped != secret {
		s = strings.ReplaceAll(s, escaped, "REDACTED")
	}
	return s
}

func redactURLString(rawURL, secret string) string {
	u, err := url.Parse(rawURL)
	if err == nil {
		q := u.Query()
		changed := false
		for _, key := range []string{"password", "guid", "token"} {
			if q.Has(key) {
				q.Set(key, "REDACTED")
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
			rawURL = u.String()
		}
	}
	return redactSecret(rawURL, secret)
}

func (bb *blueBubbles) sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	var secret string
	if bb.bridge != nil && bb.bridge.GetConnectorConfig() != nil {
		secret = bb.bridge.GetConnectorConfig().BlueBubblesPassword
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		sanitizedInner := urlErr.Err
		if sanitizedInner != nil {
			innerMsg := redactSecret(sanitizedInner.Error(), secret)
			if innerMsg != sanitizedInner.Error() {
				sanitizedInner = &redactedError{msg: innerMsg, cause: sanitizedInner}
			}
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: redactURLString(urlErr.URL, secret),
			Err: sanitizedInner,
		}
	}

	msg := err.Error()
	redacted := redactSecret(msg, secret)
	if redacted != msg {
		return &redactedError{msg: redacted, cause: err}
	}
	return err
}

func checkHTTPStatus(method, path string, resp *http.Response, body []byte) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 256 {
		snippet = snippet[:256] + "..."
	}
	return &HTTPStatusError{
		Method:     method,
		Path:       path,
		StatusCode: resp.StatusCode,
		Body:       snippet,
	}
}

func (bb *blueBubbles) apiGet(path string, queryParams map[string]string, target interface{}) (err error) {
	reqURL, err := bb.apiURL(path, queryParams)
	if err != nil {
		return bb.sanitizeError(err)
	}

	req, err := http.NewRequestWithContext(bb.context(), http.MethodGet, reqURL, nil)
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Str("path", path).Msg("Error creating GET request")
		return err
	}

	bb.bbRequestLock.Lock()
	response, err := bb.getHTTPClient(clientDefault).Do(req)
	bb.bbRequestLock.Unlock()
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Str("path", path).Msg("Error making GET request")
		return err
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Str("path", path).Msg("Error reading response body")
		return err
	}

	if err := checkHTTPStatus(http.MethodGet, path, response, responseBody); err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Int("status", response.StatusCode).Str("path", path).Msg("BlueBubbles GET request failed")
		return err
	}

	if target != nil {
		if err := json.Unmarshal(responseBody, target); err != nil {
			bb.log.Error().Err(err).Str("path", path).Msg("Error unmarshalling response body")
			return err
		}
	}

	return nil
}

func (bb *blueBubbles) apiPost(path string, payload interface{}, target interface{}) error {
	return bb.apiRequestWithClient(http.MethodPost, path, payload, target, clientDefault, false)
}

func (bb *blueBubbles) apiPut(path string, payload interface{}, target interface{}) error {
	return bb.apiRequestWithClient(http.MethodPut, path, payload, target, clientDefault, false)
}

func (bb *blueBubbles) apiSendPost(path string, payload interface{}, target interface{}) error {
	return bb.apiRequestWithClient(http.MethodPost, path, payload, target, clientSend, true)
}

func (bb *blueBubbles) apiDelete(path string, payload interface{}, target interface{}) error {
	return bb.apiRequestWithClient(http.MethodDelete, path, payload, target, clientDefault, false)
}

func (bb *blueBubbles) apiRequestWithClient(method, path string, payload interface{}, target interface{}, clientKind httpClientKind, isSend bool) (err error) {
	reqURL, err := bb.apiURL(path, nil)
	if err != nil {
		return bb.sanitizeError(err)
	}

	var bodyReader io.Reader
	if payload != nil {
		payloadJSON, err := json.Marshal(payload)
		if err != nil {
			bb.log.Error().Err(err).Str("path", path).Msg("Error marshalling payload")
			return err
		}
		bodyReader = bytes.NewBuffer(payloadJSON)
	}

	req, err := http.NewRequestWithContext(bb.context(), method, reqURL, bodyReader)
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Str("method", method).Str("path", path).Msg("Error creating request")
		return err
	}

	req.Header.Set("Content-Type", "application/json")

	bb.bbRequestLock.Lock()
	response, err := bb.getHTTPClient(clientKind).Do(req)
	bb.bbRequestLock.Unlock()
	if err != nil {
		err = bb.sanitizeError(err)
		if isSend && isTimeoutError(err) {
			err = fmt.Errorf("%w: %w", imessage.ErrSendTimeout, err)
		}
		bb.log.Error().Err(err).Str("method", method).Str("path", path).Msg("Error making request")
		return err
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		err = bb.sanitizeError(err)
		if isSend && isTimeoutError(err) {
			err = fmt.Errorf("%w: %w", imessage.ErrSendTimeout, err)
		}
		bb.log.Error().Err(err).Str("path", path).Msg("Error reading response body")
		return err
	}

	if err := checkHTTPStatus(method, path, response, responseBody); err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Int("status", response.StatusCode).Str("method", method).Str("path", path).Msg("BlueBubbles request failed")
		return err
	}

	if target != nil {
		if err := json.Unmarshal(responseBody, target); err != nil {
			bb.log.Error().Err(err).Str("path", path).Msg("Error unmarshalling response body")
			return err
		}
	}

	return nil
}

func (bb *blueBubbles) apiPostAsFormData(path string, formData map[string]interface{}, target interface{}) error {
	reqURL, err := bb.apiURL(path, nil)
	if err != nil {
		return bb.sanitizeError(err)
	}

	// Create a new buffer to store the file content
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	for key, value := range formData {
		switch v := value.(type) {
		case int, bool:
			if err := writer.WriteField(key, fmt.Sprint(v)); err != nil {
				return err
			}
		case string:
			if err := writer.WriteField(key, v); err != nil {
				return err
			}
		case formFile:
			fname := v.Filename
			if fname == "" {
				fname = "attachment"
			}
			part, err := writer.CreateFormFile(key, fname)
			if err != nil {
				bb.log.Error().Err(err).Msg("Error creating form-data field")
				return err
			}
			if _, err = part.Write(v.Data); err != nil {
				bb.log.Error().Err(err).Msg("Error writing file to form-data")
				return err
			}
		case []byte:
			part, err := writer.CreateFormFile(key, "attachment")
			if err != nil {
				bb.log.Error().Err(err).Msg("Error creating form-data field")
				return err
			}
			if _, err = part.Write(v); err != nil {
				bb.log.Error().Err(err).Msg("Error writing file to form-data")
				return err
			}
		default:
			return fmt.Errorf("unable to serialize %s (type %T) into form-data", key, v)
		}
	}

	// Close the multipart writer
	if err := writer.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(bb.context(), http.MethodPost, reqURL, &body)
	if err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Str("path", path).Msg("Error creating multipart POST request")
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	// Make the HTTP POST request
	bb.bbRequestLock.Lock()
	response, err := bb.getHTTPClient(clientMedia).Do(req)
	bb.bbRequestLock.Unlock()
	if err != nil {
		err = bb.sanitizeError(err)
		if isTimeoutError(err) {
			err = fmt.Errorf("%w: %w", imessage.ErrSendTimeout, err)
		}
		bb.log.Error().Err(err).Str("path", path).Msg("Error making POST request")
		return err
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		err = bb.sanitizeError(err)
		if isTimeoutError(err) {
			err = fmt.Errorf("%w: %w", imessage.ErrSendTimeout, err)
		}
		bb.log.Error().Err(err).Str("path", path).Msg("Error reading response body")
		return err
	}

	if err := checkHTTPStatus(http.MethodPost, path, response, responseBody); err != nil {
		err = bb.sanitizeError(err)
		bb.log.Error().Err(err).Int("status", response.StatusCode).Str("path", path).Msg("BlueBubbles multipart POST failed")
		return err
	}

	if target != nil {
		if err := json.Unmarshal(responseBody, target); err != nil {
			bb.log.Error().Err(err).Str("path", path).Msg("Error unmarshalling response body")
			return err
		}
	}

	return nil
}
