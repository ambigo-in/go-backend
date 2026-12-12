package middleware

import (
	"net/http"
	"strings"
)

const MaxBodyBytes = 1 << 20 // 1 MB

const verificationBodyLimit = 10 << 20 // 10 MB for 6 base64 images
const chatImageBodyLimit = 5 << 20     // 5 MB for multipart triage photos

func BodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := MaxBodyBytes
		// Verification upload & approval can carry up to 6 base64 images (~6-8 MB); allow 10 MB on those routes.
		if strings.Contains(r.URL.Path, "/driver/verification/update") ||
			strings.Contains(r.URL.Path, "/admin/drivers/unverified/accept") {
			limit = verificationBodyLimit
		} else if strings.Contains(r.URL.Path, "/rides/chat/image") {
			limit = chatImageBodyLimit
		}
		r.Body = http.MaxBytesReader(w, r.Body, int64(limit))
		next.ServeHTTP(w, r)
	})
}
