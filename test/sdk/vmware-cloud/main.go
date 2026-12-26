// Command vmware-cloud calls the official Go client of VMware Cloud on AWS for
// test/e2e/vmware_cloud.py. It reads the API token from its environment, gets an
// access token as terraform-provider-vmc does, and then answers one call per
// line: {"call": "Sddcs.Get", "args": [...]}.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/runtime/bindings"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/protocol/client"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/security"
	"github.com/vmware/vsphere-automation-sdk-go/services/vmc"
	"github.com/vmware/vsphere-automation-sdk-go/services/vmc/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/vmc/orgs"
	"github.com/vmware/vsphere-automation-sdk-go/services/vmc/orgs/account_link"
	"github.com/vmware/vsphere-automation-sdk-go/services/vmc/orgs/sddcs"
	"github.com/vmware/vsphere-automation-sdk-go/services/vmc/orgs/sddcs/dns"
)

const exchange = "/csp/gateway/am/api/auth/api-tokens/authorize"

func signIn(base, token string) (string, error) {
	response, err := http.PostForm(base+exchange, url.Values{"refresh_token": {token}})
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%d %s", response.StatusCode, body)
	}
	var answer struct {
		AccessToken string `json:"access_token"`
	}
	return answer.AccessToken, json.Unmarshal(body, &answer)
}

// call runs a method of a client with arguments that have the names of the SDK.
func call(clients map[string]any, name string, args []json.RawMessage) (any, error) {
	owner, method, _ := strings.Cut(name, ".")
	run := reflect.ValueOf(clients[owner]).MethodByName(method)
	if len(args) > run.Type().NumIn() {
		return nil, errors.New("too many arguments")
	}
	in := []reflect.Value{}
	for i := range run.Type().NumIn() {
		value := reflect.New(run.Type().In(i))
		if i < len(args) {
			if err := json.Unmarshal(args[i], value.Interface()); err != nil {
				return nil, err
			}
		}
		in = append(in, value.Elem())
	}
	out := run.Call(in)
	if err, failed := out[len(out)-1].Interface().(error); failed {
		return nil, err
	}
	if task, ok := out[0].Interface().(model.Task); ok {
		cluster := ""
		if task.Params != nil {
			cluster, _ = task.Params.String("clusterId")
		}
		return map[string]any{"Task": task, "ClusterId": cluster}, nil
	}
	return out[0].Interface(), nil
}

// failure is the name that the client gives an error, and the answer behind it.
func failure(err error) map[string]any {
	kind := reflect.Indirect(reflect.ValueOf(err))
	result := map[string]any{"error": kind.Type().Name(), "message": err.Error()}
	if kind.Kind() == reflect.Struct && kind.FieldByName("Data").IsValid() {
		if answer, ok := kind.FieldByName("Data").Interface().(*data.StructValue); ok && answer != nil {
			if read, problems := bindings.NewTypeConverter().ConvertToGolang(answer, model.ErrorResponseBindingType()); problems == nil {
				result["response"] = read
			}
		}
	}
	return result
}

func run() error {
	base := os.Args[1]
	token, err := signIn(base, os.Getenv("VMC_API_TOKEN"))
	if err != nil {
		return err
	}
	c := client.NewConnector(base, client.UsingRest(nil), client.WithHttpClient(http.DefaultClient), client.WithSecurityContext(security.NewOauthSecurityContext(token)))
	clients := map[string]any{
		"Orgs": vmc.NewOrgsClient(c), "Sddcs": orgs.NewSddcsClient(c), "Tasks": orgs.NewTasksClient(c), "AccountLink": orgs.NewAccountLinkClient(c),
		"ConnectedAccounts": account_link.NewConnectedAccountsClient(c), "CompatibleSubnets": account_link.NewCompatibleSubnetsClient(c), "SddcConnections": account_link.NewSddcConnectionsClient(c),
		"Clusters": sddcs.NewClustersClient(c), "Esxs": sddcs.NewEsxsClient(c), "Primarycluster": sddcs.NewPrimaryclusterClient(c), "Convert": sddcs.NewConvertClient(c), "PrivateDNS": dns.NewPrivateClient(c),
	}
	lines, out := bufio.NewScanner(os.Stdin), json.NewEncoder(os.Stdout)
	for lines.Scan() {
		var request struct {
			Call string
			Args []json.RawMessage
		}
		if err = json.Unmarshal(lines.Bytes(), &request); err != nil {
			return err
		}
		answer := map[string]any{}
		if value, err := call(clients, request.Call, request.Args); err != nil {
			answer = failure(err)
		} else {
			answer["value"] = value
		}
		if err = out.Encode(answer); err != nil {
			return err
		}
	}
	return lines.Err()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
