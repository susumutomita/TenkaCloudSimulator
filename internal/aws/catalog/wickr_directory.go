package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// ----- security groups -----

// wickrGroupRow is a new group. The administration guide gives the password
// rules that a group has from the start.
func (q *request) wickrGroupRow(name string, settings map[string]any) row {
	all := map[string]any{"passwordRequirements": map[string]any{"minLength": 8, "lowercase": 0, "uppercase": 0, "numbers": 0, "symbols": 0}}
	maps.Copy(all, settings)
	return row{Kind: "securityGroup", ID: newID("alnum:8", ""), Name: name, Document: map[string]any{
		"name": name, "isDefault": false, "modified": q.now().Unix(), "securityGroupSettings": all}}
}

func wickrCheckGroup(input map[string]any) error {
	if name, sent := input["name"].(string); sent && strings.TrimSpace(name) == "" {
		return wickrInvalid("name", "The name must not be empty.")
	}
	return nil
}

func wickrCreateGroup(q *request, tx *sql.Tx, network row) ([]wickrDone, error) {
	settings, _ := q.input["securityGroupSettings"].(map[string]any)
	if err := wickrGroupRules(settings); err != nil {
		return nil, err
	}
	group := q.wickrGroupRow(dataText(q.input["name"]), settings)
	return []wickrDone{{ID: group.ID}}, q.wickrInsert(tx, &network, group)
}

// wickrNewGroup answers with the group as CreateSecurityGroup made it.
func wickrNewGroup(q *request, done []wickrDone, at time.Time) map[string]any {
	settings, _ := q.input["securityGroupSettings"].(map[string]any)
	group := q.wickrGroupRow(dataText(q.input["name"]), settings)
	group.ID, group.Document["modified"] = done[0].ID, at.Unix()
	return map[string]any{"securityGroup": wickrGroupView(group, 0)}
}

// wickrGroupView describes a group. Its active members are users that joined
// the network with a client, and nobody can.
func wickrGroupView(r row, bots int64) map[string]any {
	view := maps.Clone(r.Document)
	view["id"], view["activeMembers"], view["botMembers"] = r.ID, 0, bots
	return view
}

// wickrGroupBots counts the bots of each group of a network.
func (q *request) wickrGroupBots(tx *sql.Tx, network row) (map[string]int64, error) {
	bots, err := q.wickrMembers(tx, network, "bot")
	counts := map[string]int64{}
	for _, bot := range bots {
		counts[dataText(bot.Document["groupId"])]++
	}
	return counts, err
}

func (q *request) wickrMembers(tx *sql.Tx, network row, kind string) ([]row, error) {
	return list(tx, wickrModel, q.region, kind, network.ID)
}

func wickrGetGroup(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	group, err := q.wickrFind(tx, "securityGroup", network.ID, "groupId")
	if err != nil {
		return nil, err
	}
	bots, err := q.wickrGroupBots(tx, network)
	return map[string]any{"securityGroup": wickrGroupView(group, bots[group.ID])}, err
}

func wickrListGroups(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	groups, err := q.wickrMembers(tx, network, "securityGroup")
	if err != nil {
		return nil, err
	}
	bots, err := q.wickrGroupBots(tx, network)
	if err != nil {
		return nil, err
	}
	return q.wickrPage("securityGroups", groups, func(r row, name string) string {
		if name == "id" {
			return r.ID
		}
		return r.Name
	}, func(r row) map[string]any { return wickrGroupView(r, bots[r.ID]) })
}

func wickrListGroupUsers(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	if _, err := q.wickrFind(tx, "securityGroup", network.ID, "groupId"); err != nil {
		return nil, err
	}
	return wickrListUsers(q, tx, network)
}

func wickrUpdateGroup(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	group, err := q.wickrFind(tx, "securityGroup", network.ID, "groupId")
	if err != nil {
		return nil, err
	}
	if name, sent := q.input["name"].(string); sent {
		group.Name, group.Document["name"] = name, name
	}
	if changes, sent := q.input["securityGroupSettings"].(map[string]any); sent {
		settings, _ := group.Document["securityGroupSettings"].(map[string]any)
		maps.Copy(settings, changes)
		if err := wickrGroupRules(settings); err != nil {
			return nil, err
		}
	}
	group.Document["modified"] = q.now().Unix()
	if err := wickrUpdate(tx, group); err != nil {
		return nil, err
	}
	bots, err := q.wickrGroupBots(tx, network)
	return map[string]any{"securityGroup": wickrGroupView(group, bots[group.ID])}, err
}

// wickrDeleteGroup moves the members of the group to the default group, as the
// administration guide says.
func wickrDeleteGroup(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	group, err := q.wickrFind(tx, "securityGroup", network.ID, "groupId")
	if err != nil {
		return nil, err
	}
	if group.Document["isDefault"] == true {
		return nil, wickrInvalid("groupId", "The default security group cannot be deleted.")
	}
	groups, err := q.wickrMembers(tx, network, "securityGroup")
	if err != nil {
		return nil, err
	}
	fallback := slices.IndexFunc(groups, func(r row) bool { return r.Document["isDefault"] == true })
	if fallback < 0 {
		return nil, errors.New("the AWS Wickr network has no default security group; preserved for explicit repair")
	}
	home := groups[fallback].ID
	users, err := q.wickrMembers(tx, network, "user")
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		in, moved := wickrTexts(user.Document["securityGroups"]), []string{}
		if !slices.Contains(in, group.ID) {
			continue
		}
		for _, id := range in {
			if id == group.ID {
				id = home
			}
			if !slices.Contains(moved, id) {
				moved = append(moved, id)
			}
		}
		user.Document["securityGroups"] = moved
		if err := updateUnchecked(tx, user); err != nil {
			return nil, err
		}
	}
	bots, err := q.wickrMembers(tx, network, "bot")
	if err != nil {
		return nil, err
	}
	for _, bot := range bots {
		if bot.Document["groupId"] != group.ID {
			continue
		}
		bot.Document["groupId"] = home
		if err := updateUnchecked(tx, bot); err != nil {
			return nil, err
		}
	}
	return map[string]any{"message": "The security group was deleted.", "networkId": network.ID, "groupId": group.ID}, deleteRow(tx, group)
}

func wickrTexts(value any) []string {
	items, _ := value.([]any)
	texts := make([]string, 0, len(items))
	for _, item := range items {
		texts = append(texts, dataText(item))
	}
	return texts
}

// wickrKnownGroups refuses a list of groups that names an unknown group, or one
// twice.
func (q *request) wickrKnownGroups(tx *sql.Tx, network row, field string, named []string) error {
	for i, id := range named {
		_, err := findBy(tx, wickrModel, q.region, "securityGroup", network.ID, id, "id")
		if errors.Is(err, sql.ErrNoRows) {
			return wickrInvalid(field, "The network has no security group %s.", id)
		}
		if err != nil {
			return err
		}
		if slices.Contains(named[:i], id) {
			return wickrInvalid(field, "The security group %s is named twice.", id)
		}
	}
	return nil
}

// ----- users -----

// wickrUname stands for the hash that AWS Wickr makes of a user name.
func wickrUname(name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return hex.EncodeToString(sum[:])
}

// wickrHolder returns the ID of the user or bot that has a name.
func (q *request) wickrHolder(tx *sql.Tx, network row, name string) (id string, err error) {
	err = tx.QueryRow("SELECT id FROM aws_catalog_resources WHERE service=? AND region=? AND kind IN ('user','bot') AND parent=? AND name=?",
		wickrModel, q.region, network.ID, strings.ToLower(name)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// wickrCheckPerson checks the members of a new user or of the changes of one.
func wickrCheckPerson(path string, person map[string]any) error {
	for _, member := range []string{"inviteCode", "inviteCodeTtl", "codeValidation"} {
		if _, sent := person[member]; sent {
			return wickrInvalid(path+member, "This is only for networks under preview.")
		}
	}
	if name, sent := person["username"].(string); sent && wickrBadName(name) {
		return wickrInvalid(path+"username", "The name must not be empty or have spaces.")
	}
	if groups, sent := person["securityGroupIds"].([]any); sent && len(groups) == 0 {
		return wickrInvalid(path+"securityGroupIds", "A user needs a security group.")
	}
	return nil
}

func wickrCheckNewUsers(input map[string]any) error {
	if err := wickrBatch("users")(input); err != nil {
		return err
	}
	for i, person := range input["users"].([]any) {
		if err := wickrCheckPerson(fmt.Sprintf("users[%d].", i), person.(map[string]any)); err != nil {
			return err
		}
	}
	return nil
}

func wickrCheckUser(input map[string]any) error {
	details, _ := input["userDetails"].(map[string]any)
	return wickrCheckPerson("userDetails.", details)
}

// wickrBatch bounds the list of a batch operation.
func wickrBatch(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		if items, _ := input[member].([]any); len(items) < 1 || len(items) > wickrBatchLimit {
			return wickrInvalid(member, "A request takes 1 to %d items.", wickrBatchLimit)
		}
		return nil
	}
}

func wickrCreateUsers(q *request, tx *sql.Tx, network row) ([]wickrDone, error) {
	people, _ := q.input["users"].([]any)
	done := make([]wickrDone, 0, len(people))
	for i, item := range people {
		person, _ := item.(map[string]any)
		groups := wickrTexts(person["securityGroupIds"])
		if err := q.wickrKnownGroups(tx, network, fmt.Sprintf("users[%d].securityGroupIds", i), groups); err != nil {
			return nil, err
		}
		name := dataText(person["username"])
		holder, err := q.wickrHolder(tx, network, name)
		if err != nil {
			return nil, err
		}
		if holder != "" {
			done = append(done, wickrDone{ID: holder, Field: "username", Reason: "The name is taken in the network."})
			continue
		}
		user := row{Kind: "user", ID: newID("digits:10", ""), Name: strings.ToLower(name), Document: map[string]any{
			"username": name, "securityGroups": groups, "suspended": false, "modified": q.now().Unix()}}
		for _, member := range []string{"firstName", "lastName"} {
			if text, sent := person[member]; sent {
				user.Document[member] = text
			}
		}
		if err := q.wickrInsert(tx, &network, user); err != nil {
			return nil, err
		}
		done = append(done, wickrDone{ID: user.ID})
	}
	return done, nil
}

// wickrResults splits the outcome of a batch operation. success describes the
// item with an index.
func wickrResults(done []wickrDone, success func(i int, id string) map[string]any) map[string]any {
	successful, failed := []any{}, []any{}
	for i, one := range done {
		if one.Reason == "" {
			successful = append(successful, success(i, one.ID))
			continue
		}
		failed = append(failed, map[string]any{"userId": one.ID, "field": one.Field, "reason": one.Reason})
	}
	return map[string]any{"message": fmt.Sprintf("%d of %d succeeded.", len(successful), len(done)), "successful": successful, "failed": failed}
}

// wickrNewUsers answers with the users as BatchCreateUser made them.
func wickrNewUsers(q *request, done []wickrDone, _ time.Time) map[string]any {
	people, _ := q.input["users"].([]any)
	return wickrResults(done, func(i int, id string) map[string]any {
		document := maps.Clone(people[i].(map[string]any))
		document["securityGroups"], document["suspended"] = document["securityGroupIds"], false
		return wickrUserView(row{ID: id, Document: document})
	})
}

func wickrUserResults(_ *request, done []wickrDone, _ time.Time) map[string]any {
	return wickrResults(done, func(_ int, id string) map[string]any { return map[string]any{"userId": id} })
}

func wickrUserView(r row) map[string]any {
	view := maps.Clone(r.Document)
	view["userId"], view["securityGroupIds"], view["uname"] = r.ID, view["securityGroups"], wickrUname(dataText(view["username"]))
	view["status"], view["isAdmin"], view["isUser"], view["type"] = wickrPending, false, true, "user"
	return view
}

// wickrEachUser changes each user that a batch request names.
func wickrEachUser(change func(*sql.Tx, row) error) func(*request, *sql.Tx, row) ([]wickrDone, error) {
	return func(q *request, tx *sql.Tx, network row) ([]wickrDone, error) {
		done := []wickrDone{}
		for _, id := range wickrTexts(q.input["userIds"]) {
			user, err := findBy(tx, wickrModel, q.region, "user", network.ID, id, "id")
			if errors.Is(err, sql.ErrNoRows) {
				done = append(done, wickrDone{ID: id, Field: "userId", Reason: "The user does not exist."})
				continue
			}
			if err == nil {
				err = change(tx, user)
			}
			if err != nil {
				return nil, err
			}
			done = append(done, wickrDone{ID: id})
		}
		return done, nil
	}
}

func wickrSuspendUsers(q *request, tx *sql.Tx, network row) ([]wickrDone, error) {
	return wickrEachUser(func(tx *sql.Tx, user row) error {
		user.Document["suspended"], user.Document["modified"] = q.input["suspend"], q.now().Unix()
		return updateUnchecked(tx, user)
	})(q, tx, network)
}

func wickrLookupUnames(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	known := map[string]string{}
	users, err := q.wickrMembers(tx, network, "user")
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		name := dataText(user.Document["username"])
		known[wickrUname(name)] = name
	}
	successful, failed := []any{}, []any{}
	for _, uname := range wickrTexts(q.input["unames"]) {
		if name, ok := known[uname]; ok {
			successful = append(successful, map[string]any{"uname": uname, "username": name})
		} else {
			failed = append(failed, map[string]any{"uname": uname, "field": "uname", "reason": "The network has no user with this uname."})
		}
	}
	return map[string]any{"message": fmt.Sprintf("%d found, %d not found.", len(successful), len(failed)), "successful": successful, "failed": failed}, nil
}

func wickrGetUser(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	user, err := q.wickrFind(tx, "user", network.ID, "userId")
	if err != nil {
		return nil, err
	}
	return wickrUserView(user), nil
}

func wickrCountUsers(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	total, err := countKind(tx, wickrModel, q.region, "user", network.ID)
	return map[string]any{"pending": total, "active": 0, "rejected": 0, "remaining": max(0, wickrTrialUsers-total), "total": total}, err
}

// wickrListUsers lists the users of the network, or those of one group.
func wickrListUsers(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	users, err := q.wickrMembers(tx, network, "user")
	if err != nil {
		return nil, err
	}
	users = slices.DeleteFunc(users, func(r row) bool {
		group, sent := q.input["groupId"].(string)
		status, chosen := q.input["status"].(int64)
		return sent && !slices.Contains(wickrTexts(r.Document["securityGroups"]), group) || chosen && status != wickrPending ||
			!q.wickrMatches("username", r.Name) || !q.wickrMatches("firstName", dataText(r.Document["firstName"])) || !q.wickrMatches("lastName", dataText(r.Document["lastName"]))
	})
	return q.wickrPage("users", users, func(r row, name string) string {
		switch name {
		case "username":
			return r.Name
		case "groupId":
			return strings.Join(wickrTexts(r.Document["securityGroups"]), " ")
		}
		return dataText(r.Document[name]) // Every status is the same.
	}, wickrUserView)
}

func wickrUpdateUser(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	user, err := q.wickrFind(tx, "user", network.ID, "userId")
	if err != nil {
		return nil, err
	}
	details, _ := q.input["userDetails"].(map[string]any)
	if name, sent := details["username"].(string); sent {
		holder, err := q.wickrHolder(tx, network, name)
		if err != nil {
			return nil, err
		}
		if holder != "" && holder != user.ID {
			return nil, wickrInvalid("userDetails.username", "The name is taken in the network.")
		}
		user.Name = strings.ToLower(name)
	}
	if groups, sent := details["securityGroupIds"]; sent {
		if err := q.wickrKnownGroups(tx, network, "userDetails.securityGroupIds", wickrTexts(groups)); err != nil {
			return nil, err
		}
		user.Document["securityGroups"] = groups
	}
	for _, member := range []string{"username", "firstName", "lastName"} {
		if text, sent := details[member]; sent {
			user.Document[member] = text
		}
	}
	user.Document["modified"] = q.now().Unix()
	if err := wickrUpdate(tx, user); err != nil {
		return nil, err
	}
	view := wickrUserView(user)
	view["networkId"] = network.ID
	return view, nil
}

// A user has a device when a Wickr client signs in with it.
func wickrListDevices(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	if _, err := q.wickrFind(tx, "user", network.ID, "userId"); err != nil {
		return nil, err
	}
	return q.wickrPage("devices", nil, nil, nil)
}

// ----- bots -----

func wickrCheckBot(input map[string]any) error {
	if name, sent := input["username"].(string); sent && (wickrBadName(name) || !strings.HasSuffix(strings.ToLower(name), "bot")) {
		return wickrInvalid("username", "The name of a bot has no spaces and ends in bot.")
	}
	if input["challenge"] == "" {
		return wickrInvalid("challenge", "The password must not be empty.")
	}
	return nil
}

func wickrCreateBot(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	name, group := dataText(q.input["username"]), dataText(q.input["groupId"])
	if err := q.wickrKnownGroups(tx, network, "groupId", []string{group}); err != nil {
		return nil, err
	}
	holder, err := q.wickrHolder(tx, network, name)
	if err != nil {
		return nil, err
	}
	if holder != "" {
		return nil, wickrInvalid("username", "The name is taken in the network.")
	}
	bot := row{Kind: "bot", ID: newID("digits:10", ""), Name: strings.ToLower(name), Document: map[string]any{"username": name, "groupId": group, "suspended": false}}
	if display, sent := q.input["displayName"]; sent {
		bot.Document["displayName"] = display
	}
	view := wickrBotView(bot)
	view["message"], view["networkId"] = "The bot was created.", network.ID
	return view, q.wickrInsert(tx, &network, bot)
}

// wickrBotView describes a bot. Every bot was made with a password, which the
// simulator does not keep.
func wickrBotView(r row) map[string]any {
	view := maps.Clone(r.Document)
	view["botId"], view["uname"], view["status"], view["hasChallenge"] = r.ID, wickrUname(r.Name), wickrPending, true
	return view
}

func wickrGetBot(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	bot, err := q.wickrFind(tx, "bot", network.ID, "botId")
	if err != nil {
		return nil, err
	}
	return wickrBotView(bot), nil
}

func wickrCountBots(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	total, err := countKind(tx, wickrModel, q.region, "bot", network.ID)
	return map[string]any{"pending": total, "active": 0, "total": total}, err
}

func wickrListBots(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	bots, err := q.wickrMembers(tx, network, "bot")
	if err != nil {
		return nil, err
	}
	bots = slices.DeleteFunc(bots, func(r row) bool {
		group, sent := q.input["groupId"].(string)
		status, chosen := q.input["status"].(int64)
		return sent && r.Document["groupId"] != group || chosen && status != wickrPending ||
			!q.wickrMatches("username", r.Name) || !q.wickrMatches("displayName", dataText(r.Document["displayName"]))
	})
	return q.wickrPage("bots", bots, func(r row, name string) string {
		if name == "username" {
			return r.Name
		}
		return dataText(r.Document[name]) // A bot has no first name.
	}, wickrBotView)
}

func wickrUpdateBot(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	bot, err := q.wickrFind(tx, "bot", network.ID, "botId")
	if err != nil {
		return nil, err
	}
	if group, sent := q.input["groupId"].(string); sent {
		if err := q.wickrKnownGroups(tx, network, "groupId", []string{group}); err != nil {
			return nil, err
		}
		bot.Document["groupId"] = group
	}
	if display, sent := q.input["displayName"]; sent {
		bot.Document["displayName"] = display
	}
	if suspend, sent := q.input["suspend"]; sent {
		bot.Document["suspended"] = suspend
	}
	return map[string]any{"message": "The bot was updated."}, updateUnchecked(tx, bot)
}

func wickrDeleteBot(q *request, tx *sql.Tx, network row) (map[string]any, error) {
	bot, err := q.wickrFind(tx, "bot", network.ID, "botId")
	if err != nil {
		return nil, err
	}
	return map[string]any{"message": "The bot was deleted."}, deleteRow(tx, bot)
}

// ----- guests -----

// wickrNobody answers a list of guests. A guest is a user of another network
// who sent a message to this one, and there are no messages.
func wickrNobody(member string) wickrStep {
	return func(q *request, _ *sql.Tx, _ row) (map[string]any, error) { return q.wickrPage(member, nil, nil, nil) }
}

func wickrNoGuest(q *request, _ *sql.Tx, _ row) (map[string]any, error) {
	return nil, wickrMissing("guest user", dataText(q.input["usernameHash"]))
}
