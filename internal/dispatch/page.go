package dispatch

import (
	"embed"
	"io/fs"
)

//go:embed web
var web embed.FS

// page is the dashboard. It holds no data: everything comes from the API.
var page = func() fs.FS {
	f, err := fs.Sub(web, "web")
	if err != nil {
		panic(err)
	}
	return f
}()
