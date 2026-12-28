package dynamodb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func (p *provider) putItem(ctx context.Context, table string, v interface{}) error {
	item, err := marshalStruct(v)
	if err != nil {
		return err
	}
	return p.putRawItem(ctx, table, item)
}

// putRawItem is putItem for an already marshalled item.
func (p *provider) putRawItem(ctx context.Context, table string, item map[string]types.AttributeValue) error {
	_, err := p.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(table),
		Item:      item,
	})
	return err
}

// putItemIfAbsent writes an item only when no item with the same partition key
// (hashKey) already exists. The condition is evaluated atomically by DynamoDB,
// so it is a race-free first-writer-wins insert. On a lost race it returns a
// *types.ConditionalCheckFailedException (detect with errors.As).
func (p *provider) putItemIfAbsent(ctx context.Context, table, hashKey string, v interface{}) error {
	item, err := marshalStruct(v)
	if err != nil {
		return err
	}
	return p.putRawItemIfAbsent(ctx, table, hashKey, item)
}

// putRawItemIfAbsent is putItemIfAbsent for an already marshalled item.
func (p *provider) putRawItemIfAbsent(ctx context.Context, table, hashKey string, item map[string]types.AttributeValue) error {
	_, err := p.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           aws.String(table),
		Item:                item,
		ConditionExpression: aws.String(fmt.Sprintf("attribute_not_exists(%s)", hashKey)),
	})
	return err
}

func (p *provider) getItemByHash(ctx context.Context, table, hashKey, hashValue string, out interface{}) error {
	res, err := p.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(table),
		Key: map[string]types.AttributeValue{
			hashKey: &types.AttributeValueMemberS{Value: hashValue},
		},
	})
	if err != nil {
		return err
	}
	if len(res.Item) == 0 {
		// Wrapped so storage.IsNotFound recognises it. A bare error here made
		// "the row is absent" indistinguishable from "the query failed" for
		// every caller of every getter built on this helper — the exact
		// conflation AGENTS.md's not-found contract exists to prevent.
		return fmt.Errorf("record not found: %w", ErrNotFound)
	}
	return unmarshalItem(res.Item, out)
}

// deleteItemByHashIfExists deletes an item only if it is still present, and
// reports whether THIS call removed it. The ConditionExpression is evaluated
// atomically by DynamoDB, so under concurrent deletes of the same item exactly
// one caller sees true and the rest get ConditionalCheckFailed (returned as
// false, nil — an absent item is not an error). Used for single-use records
// where "who removed it" is the security decision, e.g. authorization codes.
func (p *provider) deleteItemByHashIfExists(ctx context.Context, table, hashKey, hashValue string) (bool, error) {
	_, err := p.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(table),
		Key: map[string]types.AttributeValue{
			hashKey: &types.AttributeValueMemberS{Value: hashValue},
		},
		ConditionExpression: aws.String("attribute_exists(" + hashKey + ")"),
	})
	if err != nil {
		var ccf *types.ConditionalCheckFailedException
		if errors.As(err, &ccf) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (p *provider) deleteItemByHash(ctx context.Context, table, hashKey, hashValue string) error {
	_, err := p.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(table),
		Key: map[string]types.AttributeValue{
			hashKey: &types.AttributeValueMemberS{Value: hashValue},
		},
	})
	return err
}

func (p *provider) scanAllRaw(ctx context.Context, table string, index *string, filter *expression.ConditionBuilder) ([]map[string]types.AttributeValue, error) {
	var built expression.Expression
	var hasFilter bool
	if filter != nil {
		e, err := expression.NewBuilder().WithFilter(*filter).Build()
		if err != nil {
			return nil, err
		}
		built = e
		hasFilter = true
	}
	var out []map[string]types.AttributeValue
	var start map[string]types.AttributeValue
	for {
		in := &dynamodb.ScanInput{
			TableName:         aws.String(table),
			ExclusiveStartKey: start,
		}
		if index != nil {
			in.IndexName = index
		}
		if hasFilter {
			in.FilterExpression = built.Filter()
			in.ExpressionAttributeNames = built.Names()
			in.ExpressionAttributeValues = built.Values()
		}
		res, err := p.client.Scan(ctx, in)
		if err != nil {
			return nil, err
		}
		out = append(out, res.Items...)
		if res.LastEvaluatedKey == nil {
			break
		}
		start = res.LastEvaluatedKey
	}
	return out, nil
}

func (p *provider) scanCount(ctx context.Context, table string, filter *expression.ConditionBuilder) (int64, error) {
	var built expression.Expression
	var hasFilter bool
	if filter != nil {
		e, err := expression.NewBuilder().WithFilter(*filter).Build()
		if err != nil {
			return 0, err
		}
		built = e
		hasFilter = true
	}
	var total int64
	var start map[string]types.AttributeValue
	for {
		in := &dynamodb.ScanInput{
			TableName:         aws.String(table),
			Select:            types.SelectCount,
			ExclusiveStartKey: start,
		}
		if hasFilter {
			in.FilterExpression = built.Filter()
			in.ExpressionAttributeNames = built.Names()
			in.ExpressionAttributeValues = built.Values()
		}
		res, err := p.client.Scan(ctx, in)
		if err != nil {
			return 0, err
		}
		total += int64(res.Count)
		if res.LastEvaluatedKey == nil {
			break
		}
		start = res.LastEvaluatedKey
	}
	return total, nil
}

func (p *provider) queryEq(ctx context.Context, table, indexName, pkAttr, pkVal string, filter *expression.ConditionBuilder) ([]map[string]types.AttributeValue, error) {
	kc := expression.Key(pkAttr).Equal(expression.Value(pkVal))
	var eb expression.Builder
	if filter != nil {
		eb = expression.NewBuilder().WithKeyCondition(kc).WithFilter(*filter)
	} else {
		eb = expression.NewBuilder().WithKeyCondition(kc)
	}
	expr, err := eb.Build()
	if err != nil {
		return nil, err
	}
	var out []map[string]types.AttributeValue
	var start map[string]types.AttributeValue
	for {
		in := &dynamodb.QueryInput{
			TableName:                 aws.String(table),
			IndexName:                 aws.String(indexName),
			KeyConditionExpression:    expr.KeyCondition(),
			ExpressionAttributeNames:  expr.Names(),
			ExpressionAttributeValues: expr.Values(),
			ExclusiveStartKey:         start,
		}
		if filter != nil {
			in.FilterExpression = expr.Filter()
		}
		res, err := p.client.Query(ctx, in)
		if err != nil {
			return nil, err
		}
		out = append(out, res.Items...)
		if res.LastEvaluatedKey == nil {
			break
		}
		start = res.LastEvaluatedKey
	}
	return out, nil
}

func (p *provider) queryEqLimit(ctx context.Context, table, indexName, pkAttr, pkVal string, filter *expression.ConditionBuilder, limit int32) ([]map[string]types.AttributeValue, error) {
	kc := expression.Key(pkAttr).Equal(expression.Value(pkVal))
	var eb expression.Builder
	if filter != nil {
		eb = expression.NewBuilder().WithKeyCondition(kc).WithFilter(*filter)
	} else {
		eb = expression.NewBuilder().WithKeyCondition(kc)
	}
	expr, err := eb.Build()
	if err != nil {
		return nil, err
	}
	in := &dynamodb.QueryInput{
		TableName:                 aws.String(table),
		IndexName:                 aws.String(indexName),
		KeyConditionExpression:    expr.KeyCondition(),
		ExpressionAttributeNames:  expr.Names(),
		ExpressionAttributeValues: expr.Values(),
		Limit:                     aws.Int32(limit),
	}
	if filter != nil {
		in.FilterExpression = expr.Filter()
	}
	if filter != nil {
		// Limit applies before the filter, so page until enough filtered items.
		in.Limit = nil
	}
	var items []map[string]types.AttributeValue
	for {
		res, err := p.client.Query(ctx, in)
		if err != nil {
			return nil, err
		}
		items = append(items, res.Items...)
		if int32(len(items)) >= limit || res.LastEvaluatedKey == nil {
			break
		}
		in.ExclusiveStartKey = res.LastEvaluatedKey
	}
	if int32(len(items)) > limit {
		items = items[:limit]
	}
	return items, nil
}

// queryEqUntil pages through the pkAttr=pkVal partition (like queryEq) but
// stops as soon as match reports a hit, instead of materializing every page
// before filtering. maxItems is a defensive circuit-breaker against unbounded
// scan cost on a pathologically large partition — NOT a realistic ceiling;
// normal callers exhaust the partition long before reaching it. match may
// return an error (e.g. a decode failure), which aborts the scan immediately
// rather than being swallowed as a non-match; on a hit it is responsible for
// capturing whatever it needs from the item (queryEqUntil only reports found/
// not-found, it does not return the raw item — callers already decode it
// inside match to test it, so returning it again would be redundant).
func (p *provider) queryEqUntil(ctx context.Context, table, indexName, pkAttr, pkVal string, maxItems int, match func(map[string]types.AttributeValue) (bool, error)) (bool, error) {
	kc := expression.Key(pkAttr).Equal(expression.Value(pkVal))
	expr, err := expression.NewBuilder().WithKeyCondition(kc).Build()
	if err != nil {
		return false, err
	}
	var start map[string]types.AttributeValue
	examined := 0
	for {
		in := &dynamodb.QueryInput{
			TableName:                 aws.String(table),
			IndexName:                 aws.String(indexName),
			KeyConditionExpression:    expr.KeyCondition(),
			ExpressionAttributeNames:  expr.Names(),
			ExpressionAttributeValues: expr.Values(),
			ExclusiveStartKey:         start,
		}
		res, err := p.client.Query(ctx, in)
		if err != nil {
			return false, err
		}
		for _, it := range res.Items {
			ok, err := match(it)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
			examined++
			if examined >= maxItems {
				p.dependencies.Log.Warn().Str("table", table).Str("partition_key", pkVal).Int("examined", examined).
					Msg("queryEqUntil: hit the scan safety cap without a match")
				return false, nil
			}
		}
		if res.LastEvaluatedKey == nil {
			return false, nil
		}
		start = res.LastEvaluatedKey
	}
}

func (p *provider) scanFilteredLimit(ctx context.Context, table string, index *string, filter *expression.ConditionBuilder, limit int32) ([]map[string]types.AttributeValue, error) {
	in := &dynamodb.ScanInput{
		TableName: aws.String(table),
		Limit:     aws.Int32(limit),
	}
	if index != nil {
		in.IndexName = index
	}
	if filter != nil {
		expr, err := expression.NewBuilder().WithFilter(*filter).Build()
		if err != nil {
			return nil, err
		}
		in.FilterExpression = expr.Filter()
		in.ExpressionAttributeNames = expr.Names()
		in.ExpressionAttributeValues = expr.Values()
	}
	res, err := p.client.Scan(ctx, in)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (p *provider) scanFilteredAll(ctx context.Context, table string, index *string, filter *expression.ConditionBuilder) ([]map[string]types.AttributeValue, error) {
	return p.scanAllRaw(ctx, table, index, filter)
}

func (p *provider) updateByHashKey(ctx context.Context, tableName, hashKeyName, hashValue string, item interface{}) error {
	return p.updateByHashKeyWithRemoves(ctx, tableName, hashKeyName, hashValue, item, nil)
}

// updateByHashKeyWithRemoves runs UpdateItem with SET from marshalled fields and optional REMOVE
// of attribute names (e.g. when mapping SQL NULL for optional pointer fields — nil is omitted from
// SET but the old DynamoDB attribute must be explicitly removed).
func (p *provider) updateByHashKeyWithRemoves(ctx context.Context, tableName, hashKeyName, hashValue string, item interface{}, removeAttrs []string) error {
	var attrs map[string]types.AttributeValue
	var err error
	switch m := item.(type) {
	case map[string]interface{}:
		attrs, err = marshalMapStringInterface(m)
	default:
		attrs, err = marshalStruct(item)
	}
	if err != nil {
		return err
	}
	delete(attrs, hashKeyName)

	names := map[string]string{}
	vals := map[string]types.AttributeValue{}
	var sets []string
	i := 0
	for k, v := range attrs {
		nk := "#n" + fmt.Sprint(i)
		vk := ":v" + fmt.Sprint(i)
		names[nk] = k
		vals[vk] = v
		sets = append(sets, nk+" = "+vk)
		i++
	}

	var removeParts []string
	for j, attr := range removeAttrs {
		rk := "#r" + fmt.Sprint(j)
		names[rk] = attr
		removeParts = append(removeParts, rk)
	}

	if len(sets) == 0 && len(removeParts) == 0 {
		return nil
	}

	var exprParts []string
	if len(sets) > 0 {
		exprParts = append(exprParts, "SET "+strings.Join(sets, ", "))
	}
	if len(removeParts) > 0 {
		exprParts = append(exprParts, "REMOVE "+strings.Join(removeParts, ", "))
	}
	updateExpr := strings.Join(exprParts, " ")

	in := &dynamodb.UpdateItemInput{
		TableName: aws.String(tableName),
		Key: map[string]types.AttributeValue{
			hashKeyName: &types.AttributeValueMemberS{Value: hashValue},
		},
		UpdateExpression:         aws.String(updateExpr),
		ExpressionAttributeNames: names,
	}
	if len(vals) > 0 {
		in.ExpressionAttributeValues = vals
	}
	_, err = p.client.UpdateItem(ctx, in)
	return err
}

func (p *provider) scanPageIter(ctx context.Context, table string, filter *expression.ConditionBuilder, pageLimit int32, startKey map[string]types.AttributeValue) ([]map[string]types.AttributeValue, map[string]types.AttributeValue, error) {
	in := &dynamodb.ScanInput{
		TableName:         aws.String(table),
		Limit:             aws.Int32(pageLimit),
		ExclusiveStartKey: startKey,
	}
	if filter != nil {
		expr, err := expression.NewBuilder().WithFilter(*filter).Build()
		if err != nil {
			return nil, nil, err
		}
		in.FilterExpression = expr.Filter()
		in.ExpressionAttributeNames = expr.Names()
		in.ExpressionAttributeValues = expr.Values()
	}
	res, err := p.client.Scan(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	return res.Items, res.LastEvaluatedKey, nil
}

func strPtr(s string) *string { return &s }

// scanProjectedAll scans the whole table returning only the named attributes.
// Attribute names go through the expression builder, so reserved words are
// aliased rather than interpolated.
func (p *provider) scanProjectedAll(ctx context.Context, table string, attrs []string) ([]map[string]types.AttributeValue, error) {
	names := make([]expression.NameBuilder, 0, len(attrs))
	for _, a := range attrs {
		names = append(names, expression.Name(a))
	}
	proj := expression.NamesList(names[0], names[1:]...)
	built, err := expression.NewBuilder().WithProjection(proj).Build()
	if err != nil {
		return nil, err
	}
	var out []map[string]types.AttributeValue
	var start map[string]types.AttributeValue
	for {
		res, err := p.client.Scan(ctx, &dynamodb.ScanInput{
			TableName:                aws.String(table),
			ExclusiveStartKey:        start,
			ProjectionExpression:     built.Projection(),
			ExpressionAttributeNames: built.Names(),
		})
		if err != nil {
			return nil, err
		}
		out = append(out, res.Items...)
		if res.LastEvaluatedKey == nil {
			break
		}
		start = res.LastEvaluatedKey
	}
	return out, nil
}

// scanProjectedPage reads one Scan page of at most limit items of table,
// projected to attrs, starting after the item whose string hash key hashKey is
// cursor ("" for the first page). It returns the items and the hash key of the
// last item evaluated, "" when the table is exhausted.
func (p *provider) scanProjectedPage(ctx context.Context, table string, attrs []string, hashKey, cursor string, limit int) ([]map[string]types.AttributeValue, string, error) {
	names := make([]expression.NameBuilder, 0, len(attrs))
	for _, a := range attrs {
		names = append(names, expression.Name(a))
	}
	built, err := expression.NewBuilder().WithProjection(expression.NamesList(names[0], names[1:]...)).Build()
	if err != nil {
		return nil, "", err
	}
	in := &dynamodb.ScanInput{
		TableName:                aws.String(table),
		Limit:                    aws.Int32(int32(limit)),
		ProjectionExpression:     built.Projection(),
		ExpressionAttributeNames: built.Names(),
	}
	if cursor != "" {
		in.ExclusiveStartKey = map[string]types.AttributeValue{hashKey: &types.AttributeValueMemberS{Value: cursor}}
	}
	res, err := p.client.Scan(ctx, in)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if k, ok := res.LastEvaluatedKey[hashKey].(*types.AttributeValueMemberS); ok {
		next = k.Value
	}
	return res.Items, next, nil
}

// batchGetByHash fetches the items whose hashKey is in values with
// BatchGetItem (chunks of 100, retrying UnprocessedKeys). The result is keyed
// by hash value; missing items are simply absent.
func (p *provider) batchGetByHash(ctx context.Context, table, hashKey string, values []string) (map[string]map[string]types.AttributeValue, error) {
	const maxBatch = 100
	out := make(map[string]map[string]types.AttributeValue, len(values))
	for start := 0; start < len(values); start += maxBatch {
		end := start + maxBatch
		if end > len(values) {
			end = len(values)
		}
		keys := make([]map[string]types.AttributeValue, 0, end-start)
		for _, v := range values[start:end] {
			keys = append(keys, map[string]types.AttributeValue{hashKey: &types.AttributeValueMemberS{Value: v}})
		}
		req := map[string]types.KeysAndAttributes{table: {Keys: keys}}
		for len(req) > 0 {
			res, err := p.client.BatchGetItem(ctx, &dynamodb.BatchGetItemInput{RequestItems: req})
			if err != nil {
				return nil, err
			}
			for _, item := range res.Responses[table] {
				if s, ok := item[hashKey].(*types.AttributeValueMemberS); ok {
					out[s.Value] = item
				}
			}
			req = res.UnprocessedKeys
		}
	}
	return out, nil
}
