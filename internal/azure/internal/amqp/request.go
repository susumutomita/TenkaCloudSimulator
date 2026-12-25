package amqp

import "context"

// cbsNode takes the tokens that a client sends for its links.
const cbsNode = "$cbs"

// authorize answers a token with success. The token of the simulator has
// already decided who the client is; this one is neither checked nor kept.
func authorize(_ context.Context, q Request) Response {
	if q.Operation != "put-token" {
		return Response{Status: 400, Description: "The node $cbs has only the operation put-token."}
	}
	return Response{Status: 202, Description: "Accepted"}
}

// request answers one request. The answer goes to the link on the same node
// whose target is the address that the request names.
func (l *link) request(ctx context.Context, data []byte) error {
	m, err := Parse(data)
	if err != nil {
		return err
	}
	list, _ := m.Decode(Properties).(List)
	properties := &fields{list: list}
	reply := l.answers(properties.text(4))
	switch {
	case properties.bad:
		return ErrMessage
	case reply == nil:
		return &Error{"amqp:precondition-failed", "No link of the session receives the answers of the node."}
	case len(reply.queue) >= maxReplies:
		return &Error{"amqp:resource-limit-exceeded", "The client did not read the answers to its last 100 requests."}
	}
	q := Request{}
	q.Properties, _ = m.Decode(Application).(Map)
	q.Operation, _ = Text(q.Properties.Get("operation"))
	q.Type, _ = Text(q.Properties.Get("type"))
	r := l.node.Answer(ctx, q)
	answer := AppendSection(nil, Properties, List{nil, nil, nil, nil, nil, properties.at(0)})
	answer = AppendSection(answer, Application, Map{{"status-code", r.Status}, {"status-description", r.Description}})
	answer = AppendSection(answer, Value, r.Body)
	reply.queue = append(reply.queue, answer)
	l.s.c.held += len(answer)
	return nil
}

// answers finds the link for the answers. Without an address, or when no link
// has it, that is the only one on the node.
func (l *link) answers(address string) *link {
	var only *link
	count := 0
	for _, other := range l.s.links {
		if other.ended || !other.Receives || other.Address != l.Address {
			continue
		}
		if address != "" && other.target == address {
			return other
		}
		only = other
		count++
	}
	if count == 1 {
		return only
	}
	return nil
}
