package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/healthappointments"
)

const healthAppointmentPrefix = "/_simulator/v1/connect-health-appointments/"

var healthAppointmentPath = regexp.MustCompile(`^([a-z0-9-]{1,64})/domains(?:/(dom-[a-z0-9]{17})/practice(?:/(interactions|end))?)?$`)

func healthAppointmentRequest(r *http.Request) (healthappointments.Request, int) {
	var in healthappointments.Request
	suffix, ok := strings.CutPrefix(r.URL.Path, healthAppointmentPrefix)
	parts := healthAppointmentPath.FindStringSubmatch(suffix)
	if !ok || parts == nil || r.URL.Path != r.URL.EscapedPath() || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return in, 404
	}
	in.Region, in.DomainID = parts[1], parts[2]
	var fields map[string]*string
	switch {
	case r.Method == "GET" && parts[3] == "":
		in.Operation = "ListDomains"
		if in.DomainID != "" {
			in.Operation = "GetPractice"
		}
	case r.Method == "POST" && in.DomainID != "":
		switch parts[3] {
		case "":
			in.Operation = "StartPractice"
			fields = map[string]*string{"fixture": &in.Fixture}
		case "end":
			in.Operation = "EndPractice"
			fields = map[string]*string{"revision": &in.Revision}
		case "interactions":
			in.Operation = "RecordInteraction"
			fields = map[string]*string{"revision": &in.Revision, "visitor": &in.Visitor, "action": &in.Action, "slot": &in.Slot}
		}
	default:
		return in, 404
	}
	if !localTextFields(r, 1024, fields) {
		return in, 400
	}
	return in, 200
}

func healthAppointmentsAPI(store *healthappointments.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, message string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
		}
		if !localActorRequest(r) || !healthappointments.Operator(r.Context()) {
			fail(403, healthappointments.ErrDenied.Error())
			return
		}
		in, status := healthAppointmentRequest(r)
		if status != 200 {
			fail(status, healthappointments.ErrInvalid.Error())
			return
		}
		result, err := store.Run(r.Context(), in)
		switch err {
		case nil:
			switch in.Operation {
			case "EndPractice":
				w.WriteHeader(204)
				return
			case "StartPractice":
				w.WriteHeader(201)
			}
			_ = json.NewEncoder(w).Encode(result)
		case healthappointments.ErrMissing:
			fail(404, err.Error())
		case healthappointments.ErrDenied:
			fail(403, err.Error())
		case healthappointments.ErrInvalid:
			fail(400, err.Error())
		case healthappointments.ErrConflict:
			fail(409, err.Error())
		default:
			fail(500, "Could not read or update appointment practice.")
		}
	}
}
