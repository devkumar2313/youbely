package main

import "net/http"

func noCacheMiddleware(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        // Tell the browser NOT to cache this response
        w.Header().Set("Cache-Control", "no-store")
        
        // Pass the request to the next handler in the chain
        next.ServeHTTP(w, r)
    })
}