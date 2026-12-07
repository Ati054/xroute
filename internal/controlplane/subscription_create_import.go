package controlplane

import (
	"errors"
	"fmt"
	"io"
	"net/http"
)

type newImportContextKey struct{}

const subscriptionImportRequestLimit = defaultSubscriptionBytes + 128<<10

type newSubscriptionImport struct {
	url     string
	secrets []pendingEntitySecret
}

func (server *Server) importNewSubscription(response http.ResponseWriter, request *http.Request) {
	session, ok := server.requireCSRF(response, request)
	if !ok {
		return
	}
	const itemLimit = 64 << 10
	request.Body = http.MaxBytesReader(response, request.Body, subscriptionImportRequestLimit)
	reader, err := request.MultipartReader()
	invalid := func() {
		server.writeErrorResponse(response, request, http.StatusUnprocessableEntity, "invalid_item", "Supply subscription settings and either an HTTPS URL or a subscription file.")
	}
	readFailure := func(err error) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			server.writeErrorResponse(response, request, http.StatusRequestEntityTooLarge, "request_too_large", "Subscription import exceeds its size limit.")
			return
		}
		invalid()
	}
	if err != nil {
		invalid()
		return
	}
	var item map[string]any
	var file []byte
	seen := map[string]bool{}
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			readFailure(err)
			return
		}
		name := part.FormName()
		if seen[name] || (name != "item" && name != "file") {
			invalid()
			return
		}
		seen[name] = true
		limit := int64(itemLimit)
		if name == "file" {
			limit = defaultSubscriptionBytes
		}
		data, err := io.ReadAll(io.LimitReader(part, limit+1))
		if int64(len(data)) > limit {
			server.writeErrorResponse(response, request, http.StatusRequestEntityTooLarge, "request_too_large", "Subscription import exceeds its size limit.")
			return
		}
		if err != nil {
			readFailure(err)
			return
		}
		if len(data) == 0 {
			invalid()
			return
		}
		if name == "file" {
			file = data
		} else {
			item, err = decodeObject(data)
			if err != nil {
				invalid()
				return
			}
		}
	}
	if !entityIDPattern.MatchString(subscriptionText(item["id"])) {
		invalid()
		return
	}
	kind := subscriptionText(item["source_kind"])
	rawURL, _ := item["url"].(string)
	if !((kind == "file" && seen["file"] && rawURL == "") || ((kind == "url" || kind == "") && !seen["file"] && rawURL != "")) {
		invalid()
		return
	}
	for _, private := range []string{"url_secret_ref", "file_source_id", "server_link"} {
		if _, ok := item[private]; ok {
			invalid()
			return
		}
	}
	if len(file) > boundedSubscriptionInteger(item["max_download_bytes"], defaultSubscriptionBytes, 1024, defaultSubscriptionBytes) {
		server.writeErrorResponse(response, request, http.StatusRequestEntityTooLarge, "request_too_large", "Subscription import exceeds its size limit.")
		return
	}
	server.createImportedSubscription(response, request, fmt.Sprint(session["sub"]), item, file, rawURL)
}
