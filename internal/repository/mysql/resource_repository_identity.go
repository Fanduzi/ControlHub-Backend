package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func getResourceForUpdate(ctx context.Context, tx *sql.Tx, id uint64) (*model.Resource, error) {
	item, err := scanResource(tx.QueryRowContext(ctx, "select "+resourceColumns+" from resources where id = ? for update", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock resource %d: %w", id, err)
	}
	if err := loadResourceIdentity(ctx, tx, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

func lockResourceRows(ctx context.Context, tx *sql.Tx, ids ...uint64) error {
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var last uint64
	for _, id := range ids {
		if id == last {
			continue
		}
		var locked uint64
		if err := tx.QueryRowContext(ctx, `select id from resources where id = ? for update`, id).Scan(&locked); errors.Is(err, sql.ErrNoRows) {
			return service.ErrResourceNotFound
		} else if err != nil {
			return fmt.Errorf("lock resource %d: %w", id, err)
		}
		last = id
	}
	return nil
}

type resourceIdentityQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadResourceIdentity(ctx context.Context, q resourceIdentityQueryer, item *model.Resource) error {
	aliasRows, err := q.QueryContext(ctx, `select alias from resource_aliases where resource_id = ? order by alias`, item.ID)
	if err != nil {
		return fmt.Errorf("list aliases for resource %d: %w", item.ID, err)
	}
	defer aliasRows.Close()
	item.Aliases = []string{}
	for aliasRows.Next() {
		var alias string
		if err := aliasRows.Scan(&alias); err != nil {
			return err
		}
		item.Aliases = append(item.Aliases, alias)
	}
	if err := aliasRows.Err(); err != nil {
		return err
	}
	aliasRows.Close()

	identifierRows, err := q.QueryContext(ctx, `select external_system, external_value from resource_external_identifiers where resource_id = ? order by external_system, external_value`, item.ID)
	if err != nil {
		return fmt.Errorf("list external identifiers for resource %d: %w", item.ID, err)
	}
	defer identifierRows.Close()
	item.ExternalIdentifiers = []model.ResourceExternalIdentifier{}
	for identifierRows.Next() {
		var identifier model.ResourceExternalIdentifier
		if err := identifierRows.Scan(&identifier.System, &identifier.Value); err != nil {
			return err
		}
		item.ExternalIdentifiers = append(item.ExternalIdentifiers, identifier)
		if identifier.System == "legacy" {
			item.ExternalID = identifier.Value
		}
	}
	if err := identifierRows.Err(); err != nil {
		return err
	}
	item.Source = string(item.Origin)
	return nil
}

func attachResourceIdentities(ctx context.Context, q resourceIdentityQueryer, items []model.Resource) error {
	if len(items) == 0 {
		return nil
	}
	index := make(map[uint64]int, len(items))
	allIDs := make([]uint64, len(items))
	for i := range items {
		items[i].Aliases = []string{}
		items[i].ExternalIdentifiers = []model.ResourceExternalIdentifier{}
		items[i].Source = string(items[i].Origin)
		index[items[i].ID] = i
		allIDs[i] = items[i].ID
	}

	for start := 0; start < len(allIDs); start += resourceIDLookupBatchSize {
		end := min(start+resourceIDLookupBatchSize, len(allIDs))
		chunk := allIDs[start:end]
		inClause := buildInClause(len(chunk))
		args := uint64Args(chunk)

		aliasRows, err := q.QueryContext(ctx, `select resource_id, alias from resource_aliases where resource_id in (`+inClause+`) order by resource_id, alias`, args...)
		if err != nil {
			return fmt.Errorf("list aliases: %w", err)
		}
		for aliasRows.Next() {
			var resourceID uint64
			var alias string
			if err := aliasRows.Scan(&resourceID, &alias); err != nil {
				_ = aliasRows.Close()
				return err
			}
			if i, ok := index[resourceID]; ok {
				items[i].Aliases = append(items[i].Aliases, alias)
			}
		}
		if err := aliasRows.Err(); err != nil {
			_ = aliasRows.Close()
			return err
		}
		if err := aliasRows.Close(); err != nil {
			return err
		}

		identifierRows, err := q.QueryContext(ctx, `select resource_id, external_system, external_value from resource_external_identifiers where resource_id in (`+inClause+`) order by resource_id, external_system, external_value`, args...)
		if err != nil {
			return fmt.Errorf("list external identifiers: %w", err)
		}
		for identifierRows.Next() {
			var resourceID uint64
			var identifier model.ResourceExternalIdentifier
			if err := identifierRows.Scan(&resourceID, &identifier.System, &identifier.Value); err != nil {
				_ = identifierRows.Close()
				return err
			}
			if i, ok := index[resourceID]; ok {
				items[i].ExternalIdentifiers = append(items[i].ExternalIdentifiers, identifier)
				if identifier.System == "legacy" {
					items[i].ExternalID = identifier.Value
				}
			}
		}
		if err := identifierRows.Err(); err != nil {
			_ = identifierRows.Close()
			return err
		}
		if err := identifierRows.Close(); err != nil {
			return err
		}
	}
	return nil
}

func insertResourceIdentityTx(ctx context.Context, tx *sql.Tx, resourceID, environmentID uint64, aliases []string, identifiers []model.ResourceExternalIdentifier) error {
	seenAliases := make(map[string]bool, len(aliases))
	for _, rawAlias := range aliases {
		alias := strings.ToLower(strings.TrimSpace(rawAlias))
		if seenAliases[alias] {
			continue
		}
		seenAliases[alias] = true
		if _, err := tx.ExecContext(ctx, `insert into resource_aliases (resource_id, environment_id, alias) values (?, ?, ?)`, resourceID, environmentID, alias); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return conflict
			}
			return fmt.Errorf("insert alias for resource %d: %w", resourceID, err)
		}
	}
	seenIdentifiers := make(map[string]bool, len(identifiers))
	for _, identifier := range identifiers {
		identifier.System = strings.ToLower(strings.TrimSpace(identifier.System))
		identifier.Value = strings.TrimSpace(identifier.Value)
		key := identifier.System + "\x00" + identifier.Value
		if seenIdentifiers[key] {
			continue
		}
		seenIdentifiers[key] = true
		if _, err := tx.ExecContext(ctx, `insert into resource_external_identifiers (resource_id, external_system, external_value) values (?, ?, ?)`, resourceID, identifier.System, identifier.Value); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return conflict
			}
			return fmt.Errorf("insert external identifier for resource %d: %w", resourceID, err)
		}
	}
	return nil
}

func replaceResourceIdentityTx(ctx context.Context, tx *sql.Tx, resourceID, environmentID uint64, input model.ResourceUpdateInput) error {
	if input.Aliases != nil {
		if _, err := tx.ExecContext(ctx, `delete from resource_aliases where resource_id = ?`, resourceID); err != nil {
			return fmt.Errorf("delete aliases for resource %d: %w", resourceID, err)
		}
		if err := insertResourceIdentityTx(ctx, tx, resourceID, environmentID, *input.Aliases, nil); err != nil {
			return err
		}
	} else if input.EnvironmentID != nil {
		if _, err := tx.ExecContext(ctx, `update resource_aliases set environment_id = ? where resource_id = ?`, environmentID, resourceID); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return conflict
			}
			return fmt.Errorf("move aliases for resource %d: %w", resourceID, err)
		}
	}
	if input.ExternalIdentifiers != nil {
		if _, err := tx.ExecContext(ctx, `delete from resource_external_identifiers where resource_id = ?`, resourceID); err != nil {
			return fmt.Errorf("delete external identifiers for resource %d: %w", resourceID, err)
		}
		if err := insertResourceIdentityTx(ctx, tx, resourceID, environmentID, nil, *input.ExternalIdentifiers); err != nil {
			return err
		}
	}
	return nil
}
