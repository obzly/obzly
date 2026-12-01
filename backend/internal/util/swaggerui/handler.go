// Package swaggerui serves the Swagger UI bundle (swaggo/files v2) and the API
// description swag generated (registered by importing obzly/swagger).
package swaggerui

import (
	"io/fs"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	swaggerfiles "github.com/swaggo/files/v2"
	"github.com/swaggo/swag"
)

// initializer replaces the bundle's own, which loads the petstore example.
const initializer = `window.onload = function () {
  window.ui = SwaggerUIBundle({
    url: "doc.json",
    dom_id: "#swagger-ui",
    deepLinking: true,
    presets: [SwaggerUIBundle.presets.apis, SwaggerUIStandalonePreset],
    plugins: [SwaggerUIBundle.plugins.DownloadUrl],
    layout: "StandaloneLayout",
  });
};
`

// Handler serves GET <prefix>/*any: index.html, doc.json and the bundle.
func Handler() gin.HandlerFunc {
	files := http.FileServerFS(swaggerfiles.FS)
	index, indexErr := fs.ReadFile(swaggerfiles.FS, "index.html")
	return func(ctx *gin.Context) {
		switch name := strings.TrimPrefix(ctx.Param("any"), "/"); name {
		case "":
			ctx.Redirect(http.StatusMovedPermanently, "index.html")
		case "index.html":
			// Served here: the file server redirects /index.html to the
			// directory, which redirects back.
			if indexErr != nil {
				ctx.Status(http.StatusInternalServerError)
				return
			}
			ctx.Data(http.StatusOK, "text/html; charset=utf-8", index)
		case "doc.json":
			doc, err := swag.ReadDoc()
			if err != nil {
				ctx.Status(http.StatusInternalServerError)
				return
			}
			ctx.Data(http.StatusOK, "application/json; charset=utf-8", []byte(doc))
		case "swagger-initializer.js":
			ctx.Data(http.StatusOK, "text/javascript; charset=utf-8", []byte(initializer))
		default:
			request := ctx.Request.Clone(ctx.Request.Context())
			request.URL.Path = "/" + name
			files.ServeHTTP(ctx.Writer, request)
		}
	}
}
