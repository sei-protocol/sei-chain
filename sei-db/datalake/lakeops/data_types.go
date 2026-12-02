// Package lakeops implements operations on the data a node keeps in a data lake: inspecting it, moving objects in and
// out of it, pruning it, rolling it back, and bootstrapping a node's local storage from it. Its functions return their
// results and never print.
package lakeops

import "github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"

// BlocksTypeName is the name of the blocks data type.
const BlocksTypeName = "blocks"

// AppQCsTypeName is the name of the AppQCs data type.
const AppQCsTypeName = "app-qcs"

// DataType is one kind of object a node uploads to the data lake, keyed by block number in a store of its own.
type DataType struct {
	// The type's name, such as in a --skip-<name> flag.
	Name string

	// The name of the type's store in the bucket.
	StoreName string

	// Whether the type's store allows gaps between its keys.
	GapsAllowed bool
}

// DataTypes returns every type a node uploads, each after the types it depends on. Operations that add objects
// process the types in this order, and operations that remove objects process them in reverse, so an interrupted
// operation never leaves an object whose dependency is gone.
func DataTypes() []DataType {
	return []DataType{
		{Name: BlocksTypeName, StoreName: blocklake.BlocksStoreName, GapsAllowed: false},
		// An AppQC depends on the block of the same number.
		{Name: AppQCsTypeName, StoreName: blocklake.AppQCsStoreName, GapsAllowed: false},
	}
}

// DataTypesForRemoval returns DataTypes() in the order operations that remove objects process them.
func DataTypesForRemoval() []DataType {
	types := DataTypes()
	for i, j := 0, len(types)-1; i < j; i, j = i+1, j-1 {
		types[i], types[j] = types[j], types[i]
	}
	return types
}
