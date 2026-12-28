package application

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
)

// ManagementOperation is the shared machine API and MCP request contract.
// Execution belongs to application services; these definitions grant no access.
type ManagementOperation struct {
	Name        string
	Description string
	ReadOnly    bool
	Properties  map[string]any
	Required    []string
}

type ManagementArguments struct {
	ApplicationID int64                   `json:"application_id"`
	DomainID      int64                   `json:"domain_id"`
	RoutingID     int64                   `json:"routing_id"`
	ServiceName   string                  `json:"service_name"`
	Name          string                  `json:"name"`
	FolderName    string                  `json:"folder_name"`
	OriginalName  string                  `json:"original_name"`
	Value         string                  `json:"value"`
	Owner         string                  `json:"owner"`
	Username      string                  `json:"username"`
	Password      string                  `json:"password"`
	Databases     []string                `json:"databases"`
	Configuration ApplicationServiceInput `json:"configuration"`
	Routing       RoutingInput            `json:"routing"`
	Provider      string                  `json:"provider"`
	Version       string                  `json:"version"`
	DefaultUser   string                  `json:"default_user"`
	Action        string                  `json:"action"`
	Tag           string                  `json:"tag"`
	Digest        string                  `json:"digest"`
	Parameters    *OneOffRunParameters    `json:"parameters"`
	Settings      ProxySettingsInput      `json:"settings"`
}

// ManagementOperations lists only operations supported by the service layer.
func ManagementOperations() []ManagementOperation {
	str := map[string]any{"type": "string"}
	id := map[string]any{"type": "integer", "minimum": 1}
	properties := map[string]any{
		"application_id": id, "domain_id": id, "routing_id": id,
		"name": str, "folder_name": str, "service_name": str, "original_name": str,
		"value": str, "owner": str, "username": str, "password": str,
		"provider": str, "version": str, "default_user": str, "tag": str, "digest": str,
		"databases":     map[string]any{"type": "array", "items": str},
		"configuration": StructSchema(reflect.TypeFor[ApplicationServiceInput]()),
		"routing":       StructSchema(reflect.TypeFor[RoutingInput]()),
		"settings":      StructSchema(reflect.TypeFor[ProxySettingsInput]()),
		"action":        map[string]any{"type": "string", "enum": []string{"start", "stop", "restart", "run"}},
		"parameters": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"args": map[string]any{"type": "array", "maxItems": MaxOneOffRunArguments, "items": map[string]any{"type": "string", "maxLength": MaxOneOffRunArgumentBytes}},
				"env":  map[string]any{"type": "object", "maxProperties": MaxOneOffRunEnvironmentEntries, "additionalProperties": map[string]any{"type": "string", "maxLength": MaxOneOffRunEnvironmentValueBytes}, "propertyNames": map[string]any{"enum": OneOffRunEnvironmentKeys()}},
			},
		},
	}
	var result []ManagementOperation
	add := func(name, description string, read bool, required []string, optional ...string) {
		props := map[string]any{}
		for _, key := range append(append([]string{}, required...), optional...) {
			props[key] = properties[key]
		}
		result = append(result, ManagementOperation{name, description, read, props, required})
	}
	add("list_applications", "List managed applications.", true, nil)
	add("get_application", "Read application metadata.", true, []string{"application_id"})
	add("create_application", "Create an application directory and registration.", false, []string{"name", "folder_name"})
	add("rename_application", "Rename an application display name.", false, []string{"application_id", "name"})
	add("delete_application", "Delete an application and its managed resources and files.", false, []string{"application_id"})
	add("list_services", "List registered application services and runtime status.", true, []string{"application_id"})
	add("create_service", "Create a custom managed application service.", false, []string{"application_id", "configuration"})
	add("update_service", "Replace a custom application service configuration.", false, []string{"application_id", "service_name", "configuration"})
	add("delete_service", "Delete a service and its routing.", false, []string{"application_id", "service_name"})
	add("service_action", "Start, stop, restart, or run a registered service once. Parameters are accepted only for action run.", false, []string{"application_id", "service_name", "action"}, "parameters")
	add("list_service_versions", "List the registry images of a service's repository and the image it currently deploys.", true, []string{"application_id", "service_name"})
	add("switch_version", "Move a service's deployment tag to a registry image and recreate the service. Pass the image digest, or a tag to resolve within the service's repository.", false, []string{"application_id", "service_name"}, "tag", "digest")
	add("switch_application_version", "Move every eligible service's deployment tag to the image carrying the given tag in its repository and recreate those services.", false, []string{"application_id", "tag"})
	add("list_environment", "List environment names only; values are never returned.", true, []string{"application_id"})
	for _, kind := range []string{"variable", "secret"} {
		add("add_"+kind, "Add an application "+kind+". Values are not echoed.", false, []string{"application_id", "name", "value"})
		add("update_"+kind, "Update or rename an application "+kind+". Values are not echoed.", false, []string{"application_id", "original_name", "name", "value"})
		add("delete_"+kind, "Delete an application "+kind+".", false, []string{"application_id", "name"})
	}
	add("list_domains", "List application domains.", true, []string{"application_id"})
	add("create_domain", "Register an application domain.", false, []string{"application_id", "name"})
	add("delete_domain", "Delete a domain and its routings.", false, []string{"application_id", "name"})
	add("list_routings", "List routings for an application domain.", true, []string{"application_id", "domain_id"})
	add("create_routing", "Create domain routing to an application service.", false, []string{"application_id", "domain_id", "routing"})
	add("update_routing", "Replace a domain routing.", false, []string{"application_id", "domain_id", "routing_id", "routing"})
	add("delete_routing", "Delete a domain routing.", false, []string{"application_id", "domain_id", "routing_id"})
	add("get_proxy_settings", "Read the global proxy policy.", true, nil)
	add("update_proxy_settings", "Replace the global proxy policy. Omitted or empty categories are disabled. Read the policy first to preserve categories you are not changing.", false, []string{"settings"})
	add("get_application_proxy_settings", "Read an application's stored proxy overrides and the effective policy after global inheritance.", true, []string{"application_id"})
	add("update_application_proxy_settings", "Replace an application's proxy overrides. Omitted categories inherit the global policy; an included empty category disables an inherited category. Read the policy first to preserve overrides you are not changing.", false, []string{"application_id", "settings"})
	add("get_database_cluster", "Read managed database cluster metadata.", true, nil)
	add("enable_database_cluster", "Enable the managed PostgreSQL cluster.", false, []string{"version", "default_user", "password"}, "provider")
	add("disable_database_cluster", "Disable the managed database cluster.", false, nil)
	add("database_cluster_action", "Start, stop, or restart a managed database container. The provider defaults to postgres; set mariadb or mysql for those engines. Starting MariaDB or MySQL for the first time creates its container.", false, []string{"action"}, "provider")
	result[len(result)-1].Properties["action"] = map[string]any{"type": "string", "enum": []string{"start", "stop", "restart"}}
	add("list_databases", "List managed databases.", true, nil)
	add("create_database", "Create a database owned by an existing user. Create the user first; no generated credentials are returned. The provider defaults to postgres; set mariadb or mysql to use those engines, which must already be started.", false, []string{"name", "owner"}, "provider")
	add("delete_database", "Drop a managed database and its data.", false, []string{"name"})
	add("list_database_users", "List managed database users and permissions.", true, nil)
	add("create_database_user", "Create a database user with supplied credentials and database access. The provider defaults to postgres; a user can only access databases of its own provider.", false, []string{"username", "password", "databases"}, "provider")
	add("update_database_user_password", "Rotate a managed user's password.", false, []string{"username", "password"})
	add("set_database_user_permissions", "Replace a managed user's database access list.", false, []string{"username", "databases"})
	add("delete_database_user", "Delete a managed database user.", false, []string{"username"})
	return result
}

func ManagementOperationByName(name string) (ManagementOperation, bool) {
	for _, op := range ManagementOperations() {
		if op.Name == name {
			return op, true
		}
	}
	return ManagementOperation{}, false
}

// DecodeManagementArguments rejects unknown, missing, null, and mistyped fields
// before scheduling work. Service methods own domain and path validation.
func DecodeManagementArguments(op ManagementOperation, raw []byte) (ManagementArguments, error) {
	var args ManagementArguments
	invalid := errors.New("invalid management arguments")
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return args, invalid
	}
	for key, value := range fields {
		if _, ok := op.Properties[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return args, invalid
		}
	}
	for _, key := range op.Required {
		v, ok := fields[key]
		if !ok {
			return args, invalid
		}
		if key != "value" && op.Properties[key].(map[string]any)["type"] == "string" {
			var text string
			if json.Unmarshal(v, &text) != nil || strings.TrimSpace(text) == "" {
				return args, invalid
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&args) != nil || dec.Decode(new(any)) != io.EOF {
		return args, invalid
	}
	for _, key := range []string{"application_id", "domain_id", "routing_id"} {
		if v, ok := fields[key]; ok {
			var id int64
			if json.Unmarshal(v, &id) != nil || id < 1 {
				return args, invalid
			}
		}
	}
	if _, ok := fields["service_name"]; ok {
		if _, err := ValidateServiceName(args.ServiceName); err != nil {
			return args, invalid
		}
	}
	if _, ok := fields["action"]; ok && args.Action != "start" && args.Action != "stop" && args.Action != "restart" && args.Action != "run" {
		return args, invalid
	}
	if op.Name == "database_cluster_action" && args.Action == "run" {
		return args, invalid
	}
	if _, ok := fields["parameters"]; ok {
		if args.Action != "run" || args.Parameters == nil {
			return args, invalid
		}
		validated, err := ValidateOneOffRunParameters(*args.Parameters)
		if err != nil {
			return args, invalid
		}
		args.Parameters = &validated
	}
	if _, ok := fields["settings"]; ok {
		if err := ProxySettingsFromInput(args.Settings).Validate(); err != nil {
			return args, invalid
		}
	}
	return args, nil
}

// StructSchema describes the JSON form of a struct type as a JSON schema.
func StructSchema(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": StructSchema(t.Elem())}
	case reflect.Ptr:
		return StructSchema(t.Elem())
	default:
		props := map[string]any{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" {
				name = f.Name
			}
			if name == "-" {
				continue
			}
			props[name] = StructSchema(f.Type)
		}
		return map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	}
}
