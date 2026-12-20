package server

import (
	"errors"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

// TagTarget keeps the original ID and tag values together across submission attempts.
type TagTarget struct {
	id    api.PathID
	tags  ServerTags
	token bool
}

// Edit changes one key if its value still matches the lookup. A nil value removes it.
func (target TagTarget) Edit(ac *client.AlpaconClient, key string, value *string) ([]byte, error) {
	var expected *string
	if previous, ok := target.tags[key]; ok {
		expected = &previous
	}
	body := struct {
		Set      map[string]string  `json:"set,omitempty"`
		Remove   []string           `json:"remove,omitempty"`
		Expected map[string]*string `json:"expected"`
	}{Expected: map[string]*string{key: expected}}
	if value == nil {
		body.Remove = []string{key}
	} else {
		body.Set = map[string]string{key: *value}
	}
	var path string
	if target.token {
		path = api.IDURL(registrationTokenURL, target.id, "tags", nil)
	} else {
		path = api.IDURL(serverURL, target.id, "tags", nil)
	}
	result, err := ac.SendPatchRequest(path, body)
	return result, utils.MarkSubmission(err)
}

type tagRecord struct {
	ID   string     `json:"id"`
	Name string     `json:"name"`
	Tags ServerTags `json:"tags"`
}

func (r tagRecord) target(kind string) (TagTarget, error) {
	id, err := api.RequireResponseID(r.ID, kind)
	if err != nil {
		return TagTarget{}, err
	}
	if r.Tags == nil {
		return TagTarget{}, errors.New("the server did not return tags. An older server may not support tag edits")
	}
	return TagTarget{id: id, tags: r.Tags}, nil
}

// ServerTagTarget reads the current tags from the server name lookup.
func ServerTagTarget(ac *client.AlpaconClient, name string) (TagTarget, error) {
	row, err := api.ResolveByName[tagRecord](ac, api.ResolveByNameOptions{
		Endpoint:    serverURL,
		FilterKey:   "name",
		Name:        name,
		BlankMsg:    "server name is required",
		NotFoundMsg: "no server found with the given name",
	})
	if err != nil {
		return TagTarget{}, err
	}
	return row.target("server")
}

// TokenTagTarget requires a unique exact match across the registration token search results.
func TokenTagTarget(ac *client.AlpaconClient, name string) (TagTarget, error) {
	name, err := api.RequireName(name, "registration token name is required")
	if err != nil {
		return TagTarget{}, err
	}
	tokens, err := api.FetchAllPages[tagRecord](ac, registrationTokenURL, map[string]string{"search": name})
	if err != nil {
		return TagTarget{}, err
	}
	var match *tagRecord
	for i := range tokens {
		if tokens[i].Name != name {
			continue
		}
		if match != nil {
			return TagTarget{}, errors.New("more than one registration token has that name")
		}
		match = &tokens[i]
	}
	if match == nil {
		return TagTarget{}, ErrRegistrationTokenNotFound
	}
	target, err := match.target("registration token")
	target.token = true
	return target, err
}
