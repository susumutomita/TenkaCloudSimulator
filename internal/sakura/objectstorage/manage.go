package objectstorage

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/control"
)

// ManagementPath is the literal prefix of the management API. The zone is part
// of the documented URL and does not follow the zone of the host.
const ManagementPath = "/cloud/zone/is1a/api/objectstorage/1.0/"

// DataPaths are the data endpoints by site, below the mount of the provider.
func DataPaths(mount string) map[string]string {
	paths := map[string]string{}
	for _, s := range sites {
		paths[s.id] = mount + "/" + s.host()
	}
	return paths
}

// call is one admitted management request inside its transaction.
type call struct {
	*http.Request
	tx   *sql.Tx
	site site // of a site API; empty in the federation API
}

type none = control.None

func (h *Handler) manageAPI(r *http.Request) control.API {
	domain := "objectstorage.sacloud"
	if strings.HasPrefix(r.URL.Path, "/fed/") {
		domain = "fed." + domain
	}
	return control.API{Owner: h.owner, Domain: domain, Trace: true}
}

// ServeManagement answers the management API; it finds the operation under
// ManagementPath.
func (h *Handler) ServeManagement(w http.ResponseWriter, r *http.Request) {
	inner := r.Clone(r.Context())
	inner.URL.Path = strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(ManagementPath, "/"))
	if api := h.manageAPI(inner); api.Admit(w, inner) {
		api.Serve(h.manage, w, inner)
	}
}

// route checks what every operation shares and answers {"data": the result of f}.
func route[In any](h *Handler, mux *http.ServeMux, pattern string, status int, f func(call, In) (any, error)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		c, api, ok := call{Request: r}, h.manageAPI(r), true
		if id := r.PathValue("site"); id != "" {
			c.site, ok = findSite(func(s site) bool { return s.id == id })
		}
		name := r.PathValue("name")
		switch {
		case !ok:
			api.Fail(w, refuse(http.StatusNotFound, "Cluster was not found", "not_found", "path_parameter", "clusters"))
		case r.URL.RawQuery != "":
			api.Fail(w, refuse(http.StatusBadRequest, "The operation takes no query parameter", "invalid", "query", ""))
		case name != "" && !bucketName.MatchString(name):
			api.Fail(w, refuse(http.StatusBadRequest, "Bucket name is invalid", "invalid", "path_parameter", "name"))
		default:
			control.Handle(api, w, r, h.db, status, func(tx *sql.Tx, in In) (any, error) {
				c.tx = tx
				out, err := f(c, in)
				return map[string]any{"data": out}, err
			})
		}
	})
}

func (h *Handler) manageRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	route(h, mux, "GET /fed/v1/clusters", 200, func(c call, _ none) (any, error) {
		all := make([]map[string]any, len(sites))
		for i, s := range sites {
			all[i] = describeSite(c.Request, s)
		}
		return all, nil
	})
	route(h, mux, "GET /fed/v1/clusters/{id}", 200, func(c call, _ none) (any, error) {
		s, ok := findSite(func(s site) bool { return s.id == c.PathValue("id") })
		if !ok {
			return nil, refuse(http.StatusNotFound, "Cluster was not found", "not_found", "path_parameter", "clusters")
		}
		return describeSite(c.Request, s), nil
	})
	route(h, mux, "PUT /fed/v1/buckets/{name}", 201, h.putBucket)
	route(h, mux, "DELETE /fed/v1/buckets/{name}", 204, func(c call, in deleteBucketInput) (any, error) {
		return nil, h.deleteBucket(c.Context(), c.tx, c.PathValue("name"), in.Cluster)
	})

	route(h, mux, "GET /{site}/v2/account", 200, func(c call, _ none) (any, error) {
		return readAccount(c.Context(), c.tx, c.site)
	})
	route(h, mux, "POST /{site}/v2/account", 201, func(c call, _ none) (any, error) {
		result, err := c.tx.ExecContext(c.Context(), "INSERT INTO sakura_os_accounts VALUES(?,?,?) ON CONFLICT(site) DO NOTHING", c.site.id, newResourceID(), h.stamp())
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return nil, refuse(http.StatusConflict, "Site account exists", "already_exists", "path_parameter", "account")
		}
		return readAccount(c.Context(), c.tx, c.site)
	})
	route(h, mux, "DELETE /{site}/v2/account", 204, func(c call, _ none) (any, error) {
		if _, err := readAccount(c.Context(), c.tx, c.site); err != nil {
			return nil, err
		}
		if held, err := listBuckets(c.Context(), c.tx, c.site); err != nil || len(held) != 0 {
			if err == nil {
				err = refuse(http.StatusConflict, "Buckets of the site account remain, delete them beforehand.", "conflict", "path_parameter", "account")
			}
			return nil, err
		}
		_, err := c.tx.ExecContext(c.Context(), "DELETE FROM sakura_os_accounts WHERE site=?", c.site.id)
		return nil, err
	})

	// The same key operations serve the site account and a permission.
	for _, owner := range []string{"account", "permissions/{id}"} {
		base := "/{site}/v2/" + owner + "/keys"
		route(h, mux, "GET "+base, 200, func(c call, _ none) (any, error) {
			id, err := permissionID(c)
			if err != nil {
				return nil, err
			}
			return listKeys(c.Context(), c.tx, c.site, id)
		})
		route(h, mux, "POST "+base, 201, func(c call, _ none) (any, error) {
			id, err := permissionID(c)
			if err != nil {
				return nil, err
			}
			return h.createKey(c.Context(), c.tx, c.site, id)
		})
		route(h, mux, "GET "+base+"/{key}", 200, func(c call, _ none) (any, error) { return readKey(c) })
		route(h, mux, "DELETE "+base+"/{key}", 204, func(c call, _ none) (any, error) {
			k, err := readKey(c)
			if err == nil {
				_, err = c.tx.ExecContext(c.Context(), "DELETE FROM sakura_os_keys WHERE id=?", k.ID)
			}
			return nil, err
		})
	}

	route(h, mux, "GET /{site}/v2/permissions", 200, func(c call, _ none) (any, error) {
		return readPermissions(c.Context(), c.tx, c.site, 0)
	})
	route(h, mux, "POST /{site}/v2/permissions", 201, h.putPermission)
	route(h, mux, "GET /{site}/v2/permissions/{id}", 200, func(c call, _ none) (any, error) { return readPermission(c) })
	route(h, mux, "PUT /{site}/v2/permissions/{id}", 200, h.putPermission)
	route(h, mux, "DELETE /{site}/v2/permissions/{id}", 204, func(c call, _ none) (any, error) {
		p, err := readPermission(c)
		if err == nil {
			_, err = c.tx.ExecContext(c.Context(), "DELETE FROM sakura_os_permissions WHERE id=?", p.ID)
		}
		return nil, err
	})

	route(h, mux, "GET /{site}/v2/buckets", 200, func(c call, _ none) (any, error) {
		return listBuckets(c.Context(), c.tx, c.site)
	})
	route(h, mux, "GET /{site}/v2/buckets/{name}/usage", 200, func(c call, _ none) (any, error) {
		if err := siteBucket(c); err != nil {
			return nil, err
		}
		count, bytes, err := usage(c.Context(), c.tx, c.PathValue("name"))
		return map[string]any{"num_objects_per_bucket": count, "amount_gib_per_bucket": float64(bytes) / (1 << 30)}, err
	})
	route(h, mux, "GET /{site}/v2/buckets/{name}/quota", 200, func(c call, _ none) (any, error) { return bucketQuota(), siteBucket(c) })
	route(h, mux, "GET /{site}/v2/buckets/{name}/penalty", 200, func(c call, _ none) (any, error) {
		// A write over a limit is refused at once, so no bucket is ever penalized.
		if err := siteBucket(c); err != nil {
			return nil, err
		}
		return nil, refuse(http.StatusNotFound, "Penalty was not found", "not_found", "path_parameter", "name")
	})
	route(h, mux, "GET /{site}/v2/quota", 200, func(call, none) (any, error) {
		all := bucketQuota()
		all["num_root_keys"], all["num_buckets"], all["num_permissions"] = maxRootKeys, maxBuckets, maxPermissions
		all["num_keys_per_permission"], all["num_buckets_per_permission"] = maxKeysPerPermission, maxBucketsPerPermission
		return all, nil
	})
	route(h, mux, "GET /{site}/v2/status", 200, func(call, none) (any, error) {
		return map[string]any{
			"accept_new": true, "message": "Local simulator; no real storage site",
			"started_at": h.started.UTC(), "status_code": map[string]any{"id": 1, "status": "available"},
		}, nil
	})

	// The documented answer of a site whose plan is not the archive plan.
	refused := func(status int, message string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			h.manageAPI(r).Fail(w, control.Refuse(status, message, "unsupported", "path_parameter", ""))
		}
	}
	mux.HandleFunc("/{site}/v2/buckets/{name}/plan", refused(http.StatusMethodNotAllowed, "The plan type of the site is not archive"))
	for _, path := range []string{"/fed/v1/buckets/{name}/replication", "/fed/v1/buckets/{name}/replicable-targets", "/{site}/v2/buckets/{name}/encryption", "/{site}/v2/plans", "/{site}/v2/metering/buckets/{name}"} {
		mux.HandleFunc(path, refused(http.StatusNotImplemented, "The simulator does not implement this operation"))
	}
	return mux
}

// describeSite names endpoints that this process answers. The control panel of
// the real service is no part of it, so its URLs are empty.
func describeSite(r *http.Request, s site) map[string]any {
	request, _, _ := strings.Cut(r.RequestURI, "?")
	mount, _, _ := strings.Cut(request, ManagementPath)
	endpoint := r.Host + mount + "/" + s.host()
	name := s.nameJa
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Accept-Language")), "en") {
		name = s.nameEn
	}
	return map[string]any{
		"id": s.id, "region": s.region, "plan_family": "standard", "display_order": s.order,
		"display_name": name, "display_name_ja": s.nameJa, "display_name_en_us": s.nameEn,
		"endpoint_base": endpoint, "s3_endpoint": endpoint, "s3_endpoint_for_control_panel": "", "control_panel_url": "",
		"api_zone": []string{}, "storage_zone": []string{},
	}
}

func bucketQuota() map[string]any {
	return map[string]any{"num_objects_per_bucket": maxObjects, "amount_gib_per_bucket": float64(maxStoredBytes) / (1 << 30)}
}

type createBucketInput struct {
	Cluster string `json:"cluster_id"`
	Plan    *plan  `json:"plan"`
}

// deleteBucketInput is documented but optional: the official SDK sends no body.
type deleteBucketInput struct {
	control.OptionalBody
	Cluster string `json:"cluster_id"`
}

func (h *Handler) putBucket(c call, in createBucketInput) (any, error) {
	s, ok := findSite(func(s site) bool { return s.id == in.Cluster })
	if !ok {
		return nil, refuse(http.StatusNotFound, "Cluster was not found", "not_found", "body", "cluster_id")
	}
	only := plan{"standard", s.class()}
	if in.Plan != nil && *in.Plan != only {
		return nil, refuse(http.StatusBadRequest, "The site offers only the plan "+only.Class, "invalid", "body", "plan")
	}
	name := c.PathValue("name")
	return map[string]any{"cluster_id": s.id, "name": name, "plan": only}, h.createBucket(c.Context(), c.tx, s, name)
}

// siteBucket finds the bucket of the path in the site of the path.
func siteBucket(c call) error {
	var one int
	err := c.tx.QueryRowContext(c.Context(), "SELECT 1 FROM sakura_os_buckets WHERE name=? AND site=?", c.PathValue("name"), c.site.id).Scan(&one)
	if err == sql.ErrNoRows {
		return bucketMissing()
	}
	return err
}

// permissionID is 0 on the paths of the site account.
func permissionID(c call) (int64, error) {
	text := c.PathValue("id")
	if text == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != text {
		return 0, permissionMissing()
	}
	return id, nil
}

func readPermission(c call) (permission, error) {
	id, err := permissionID(c)
	if err != nil {
		return permission{}, err
	}
	found, err := readPermissions(c.Context(), c.tx, c.site, id)
	if err != nil {
		return permission{}, err
	}
	return found[0], nil
}

func readKey(c call) (accessKey, error) {
	id, err := permissionID(c)
	if err != nil {
		return accessKey{}, err
	}
	held, err := listKeys(c.Context(), c.tx, c.site, id)
	if err != nil {
		return accessKey{}, err
	}
	for _, k := range held {
		if k.ID == c.PathValue("key") {
			return k, nil
		}
	}
	return accessKey{}, refuse(http.StatusNotFound, "Access key was not found", "not_found", "path_parameter", "keys")
}

type permissionInput struct {
	Name     string `json:"display_name"`
	Controls *[]struct {
		Bucket string `json:"bucket_name"`
		Read   *bool  `json:"can_read"`
		Write  *bool  `json:"can_write"`
	} `json:"bucket_controls"`
}

func (h *Handler) putPermission(c call, in permissionInput) (any, error) {
	id, err := permissionID(c)
	if err != nil {
		return nil, err
	}
	if n := utf8.RuneCountInString(in.Name); n < 1 || n > 255 || strings.ContainsAny(in.Name, "\r\n") {
		return nil, refuse(http.StatusBadRequest, "display_name must be one line of 1 to 255 characters", "invalid", "body", "display_name")
	}
	if in.Controls == nil {
		return nil, refuse(http.StatusBadRequest, "bucket_controls is required", "required", "body", "bucket_controls")
	}
	p := permission{Name: in.Name}
	for _, item := range *in.Controls {
		if item.Read == nil || item.Write == nil {
			return nil, refuse(http.StatusBadRequest, "can_read and can_write are required", "required", "body", "bucket_controls")
		}
		p.Controls = append(p.Controls, bucketControl{Bucket: item.Bucket, Read: *item.Read, Write: *item.Write})
	}
	return h.writePermission(c.Context(), c.tx, c.site, id, p)
}
