//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package pgvector

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/searchfilter"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/source"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/storage/postgres"
)

var comparisonOperators = map[string]string{
	searchfilter.OperatorEqual:              "=",
	searchfilter.OperatorNotEqual:           "!=",
	searchfilter.OperatorGreaterThan:        ">",
	searchfilter.OperatorGreaterThanOrEqual: ">=",
	searchfilter.OperatorLessThan:           "<",
	searchfilter.OperatorLessThanOrEqual:    "<=",
}

type condConvertResult struct {
	bindsMetadataKey bool
	cond             string
	args             []any
}

// pgVectorConverter converts a filter condition to a postgres vector query.
type pgVectorConverter struct {
	metadataFieldName string
	reservedColumns   map[string]bool
}

// Load the connected server's keyword rules once per store. For example,
// system_user became reserved in PostgreSQL 16. Never share this map across stores.
func newFilterConverter(ctx context.Context, client postgres.Client, metadataFieldName string) (*pgVectorConverter, error) {
	const query = "SELECT word FROM pg_catalog.pg_get_keywords() WHERE catcode IN ('R', 'T')"
	reserved := make(map[string]bool)
	err := client.Query(ctx, func(rows *sql.Rows) error {
		for rows.Next() {
			var word string
			if err := rows.Scan(&word); err != nil {
				return err
			}
			reserved[word] = true
		}
		return rows.Err()
	}, query)
	if err != nil {
		return nil, fmt.Errorf("pgvector load column keywords: %w", err)
	}
	if len(reserved) == 0 {
		return nil, fmt.Errorf("pgvector: empty server keyword list")
	}
	return &pgVectorConverter{metadataFieldName: metadataFieldName, reservedColumns: reserved}, nil
}

// Convert converts a filter condition to a postgres vector query filter.
func (c *pgVectorConverter) Convert(cond *searchfilter.UniversalFilterCondition) (result *condConvertResult, err error) {
	defer func() {
		if recover() != nil {
			result = nil
			err = fmt.Errorf("pgvector filter conversion failed")
			log.Errorf(log.PanicPrefix+" panic during pgvector filter conversion\n%s", debug.Stack())
		}
	}()

	return c.convertCondition(cond)
}

// Match one PostgreSQL identifier, including non-ASCII characters in UTF-8 names.
var (
	bareColumn   = regexp.MustCompile(`^[A-Za-z_\x{80}-\x{10FFFF}][A-Za-z_0-9$\x{80}-\x{10FFFF}]*$`)
	quotedColumn = regexp.MustCompile(`^"([^"]|"")+"$`)
)

// filterColumn returns a quoted column for a condition format string.
func (c *pgVectorConverter) filterColumn(name string) (string, error) {
	if !utf8.ValidString(name) || strings.IndexByte(name, 0) >= 0 {
		return "", fmt.Errorf("invalid filter column")
	}
	switch {
	case bareColumn.MatchString(name):
		// PostgreSQL folds only ASCII capitals in UTF-8 identifiers.
		name = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' {
				return r + ('a' - 'A')
			}
			return r
		}, name)
		// Implicitly quoting a keyword could change its meaning.
		if c.reservedColumns[name] {
			return "", fmt.Errorf("reserved filter column requires double quotes")
		}
	case quotedColumn.MatchString(name):
		name = strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	default:
		return "", fmt.Errorf("expected a single filter column")
	}
	// The builder formats parameter indexes after combining the conditions.
	return strings.ReplaceAll(pgx.Identifier{name}.Sanitize(), "%", "%%"), nil
}

func (c *pgVectorConverter) convertFieldName(field string) (*condConvertResult, error) {
	if field == "" {
		return nil, fmt.Errorf("field is empty")
	}
	key, metadata := strings.CutPrefix(field, source.MetadataFieldPrefix)
	if metadata {
		if !utf8.ValidString(key) || strings.IndexByte(key, 0) >= 0 {
			return nil, fmt.Errorf("invalid metadata key")
		}
		field = c.metadataFieldName
	}
	column, err := c.filterColumn(field)
	if err != nil {
		return nil, err
	}
	if metadata {
		// Bind a single text key, including an empty key or one containing dots.
		return &condConvertResult{cond: column + " ->> ($%d::text)", args: []any{key}, bindsMetadataKey: true}, nil
	}
	return &condConvertResult{cond: column}, nil
}

func (c *pgVectorConverter) convertCondition(cond *searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	if cond == nil {
		return nil, fmt.Errorf("nil condition")
	}

	switch cond.Operator {
	case searchfilter.OperatorAnd, searchfilter.OperatorOr:
		return c.buildLogicalCondition(cond)
	case searchfilter.OperatorEqual, searchfilter.OperatorNotEqual,
		searchfilter.OperatorGreaterThan, searchfilter.OperatorGreaterThanOrEqual,
		searchfilter.OperatorLessThan, searchfilter.OperatorLessThanOrEqual:
		return c.buildComparisonCondition(cond)
	case searchfilter.OperatorIn, searchfilter.OperatorNotIn:
		return c.buildInCondition(cond)
	case searchfilter.OperatorLike, searchfilter.OperatorNotLike:
		return c.buildLikeCondition(cond)
	case searchfilter.OperatorBetween:
		return c.buildBetweenCondition(cond)
	default:
		return nil, fmt.Errorf("unsupported operation: %s", cond.Operator)
	}
}

func (c *pgVectorConverter) buildInCondition(cond *searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	field, err := c.convertFieldName(cond.Field)
	if err != nil {
		return nil, err
	}

	value := reflect.ValueOf(cond.Value)
	if value.Kind() != reflect.Slice || value.Len() <= 0 {
		return nil, fmt.Errorf("in operator value must be a slice with at least one value: %v", cond.Value)
	}

	itemNum := value.Len()
	field.args = slices.Grow(field.args, itemNum)
	args := make([]string, 0, itemNum)
	for i := 0; i < itemNum; i++ {
		field.args = append(field.args, value.Index(i).Interface())
		args = append(args, "$%d")
	}
	field.cond = fmt.Sprintf(`%s %s (%s)`, field.cond, strings.ToUpper(cond.Operator), strings.Join(args, ", "))
	return field, nil
}

func (c *pgVectorConverter) buildLogicalCondition(cond *searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	conds, ok := cond.Value.([]*searchfilter.UniversalFilterCondition)
	if !ok {
		return nil, fmt.Errorf("invalid logical condition: value must be of type []*searchfilter.UniversalFilterCondition: %v", cond.Value)
	}
	var condResult *condConvertResult
	for _, child := range conds {
		childFilter, err := c.convertCondition(child)
		if err != nil {
			return nil, err
		}
		if childFilter == nil || childFilter.cond == "" {
			return nil, fmt.Errorf("empty child filter")
		}
		if condResult == nil {
			condResult = childFilter
			continue
		}

		condResult.cond = fmt.Sprintf("(%s) %s (%s)", condResult.cond, strings.ToUpper(cond.Operator), childFilter.cond)
		condResult.args = append(condResult.args, childFilter.args...)
		condResult.bindsMetadataKey = condResult.bindsMetadataKey || childFilter.bindsMetadataKey
	}

	if condResult == nil {
		return nil, fmt.Errorf("empty logical condition")
	}

	return condResult, nil
}

func (c *pgVectorConverter) buildComparisonCondition(cond *searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	operator, ok := comparisonOperators[cond.Operator]
	if !ok {
		return nil, fmt.Errorf("unsupported comparison operator: %s", cond.Operator)
	}

	field, err := c.convertFieldName(cond.Field)
	if err != nil {
		return nil, err
	}

	field.cond += " " + operator + " $%d"
	field.args = append(field.args, cond.Value)
	return field, nil
}

func (c *pgVectorConverter) buildLikeCondition(cond *searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	field, err := c.convertFieldName(cond.Field)
	if err != nil {
		return nil, err
	}
	if cond.Value == nil || reflect.TypeOf(cond.Value).Kind() != reflect.String {
		return nil, fmt.Errorf("like operator value must be a string: %v", cond.Value)
	}

	field.cond += " " + strings.ToUpper(cond.Operator) + " $%d"
	field.args = append(field.args, cond.Value)
	return field, nil
}

func (c *pgVectorConverter) buildBetweenCondition(cond *searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	field, err := c.convertFieldName(cond.Field)
	if err != nil {
		return nil, err
	}
	value := reflect.ValueOf(cond.Value)
	if value.Kind() != reflect.Slice || value.Len() != 2 {
		return nil, fmt.Errorf("between operator value must be a slice with two elements: %v", cond.Value)
	}

	args := append(field.args, value.Index(0).Interface())
	args = append(args, field.args...)
	field.args = append(args, value.Index(1).Interface())
	field.cond += " >= $%d AND " + field.cond + " <= $%d"
	return field, nil
}
