//go:build example

package main

import (
	"fmt"
	"log"

	"github.com/cybergodev/json"
)

// Advanced Features Example
//
// This example demonstrates advanced JSON operations for complex use cases.
// Ideal for developers who need to work with nested structures and bulk operations.
//
// Topics covered:
// - Complex path queries and nested extraction
// - Multi-field extraction (subset objects)
// - Flat extraction from deeply nested structures
// - Working with deeply nested data
// - Batch modifications
//
// For file I/O operations, see: ./examples/10_file_operations
// For iterator functions, see: ./examples/9_iterator_functions
//
// Run: go run -tags=example ./examples/2_advanced_features

func main() {
	fmt.Println("Advanced Features - JSON Library")
	fmt.Println("=================================")

	// Complex nested data structure
	complexData := `{
		"organization": "TechCorp",
		"departments": [
			{
				"name": "Engineering",
				"teams": [
					{
						"name": "Backend",
						"members": [
							{"name": "Alice", "role": "Lead", "skills": ["Go", "Python", "Docker"]},
							{"name": "Bob", "role": "Engineer", "skills": ["Java", "Kubernetes"]}
						]
					},
					{
						"name": "Frontend",
						"members": [
							{"name": "Carol", "role": "Lead", "skills": ["React", "TypeScript"]},
							{"name": "David", "role": "Engineer", "skills": ["Vue", "CSS"]}
						]
					}
				]
			},
			{
				"name": "Sales",
				"teams": [
					{
						"name": "Enterprise",
						"members": [
							{"name": "Eve", "role": "Manager", "skills": ["Negotiation", "CRM"]}
						]
					}
				]
			}
		],
		"metadata": {
			"created": "2024-01-01",
			"tags": ["tech", "startup", "innovation"]
		}
	}`

	// 1. COMPLEX PATH QUERIES
	demonstrateComplexPaths(complexData)

	// 2. NESTED EXTRACTION
	demonstrateExtraction(complexData)

	// 3. MULTI-FIELD EXTRACTION (SUBSET OBJECTS)
	demonstrateMultiFieldExtraction(complexData)

	// 4. FLAT EXTRACTION
	demonstrateFlatExtraction(complexData)

	// 5. DEEP MODIFICATIONS
	demonstrateDeepModifications(complexData)

	// 6. BATCH OPERATIONS
	demonstrateBatchOperations(complexData)

	fmt.Println("\nAdvanced features complete!")
}

func demonstrateComplexPaths(data string) {
	fmt.Println("1. Complex Path Queries")
	fmt.Println("-----------------------")

	// Get errors are elided below (demo input is valid); see example 4.
	// Access first team of first department
	firstTeam := json.GetString(data, "departments[0].teams[0].name", "")
	fmt.Printf("   First team: %s\n", firstTeam)

	// Access last member of last team using negative index
	lastMember := json.GetString(data, "departments[0].teams[-1].members[-1].name", "")
	fmt.Printf("   Last member of last team: %s\n", lastMember)

	// Array slicing - get first 2 departments
	firstTwoDepts, _ := json.Get(data, "departments[0:2]{name}")
	fmt.Printf("   First two departments: %v\n", firstTwoDepts)

	// Deep nested access
	aliceRole := json.GetString(data, "departments[0].teams[0].members[0].role", "")
	fmt.Printf("   Alice's role: %s\n", aliceRole)

	// Access skill within nested arrays
	firstSkill := json.GetString(data, "departments[0].teams[0].members[0].skills[0]", "")
	fmt.Printf("   Alice's first skill: %s\n", firstSkill)
}

func demonstrateExtraction(data string) {
	fmt.Println("\n2. Nested Extraction")
	fmt.Println("--------------------")

	// Get errors are elided below (demo input is valid); see example 4.
	// Extract all department names
	deptNames, _ := json.Get(data, "departments{name}")
	fmt.Printf("   Department names: %v\n", deptNames)

	// Extract all team names (nested)
	teamNames, _ := json.Get(data, "departments{teams}{name}")
	fmt.Printf("   Team names (nested): %v\n", teamNames)

	// Extract all member names from first department
	memberNames, _ := json.Get(data, "departments[0].teams{members}{name}")
	fmt.Printf("   Member names: %v\n", memberNames)

	// Extract specific fields from all members
	memberRoles, _ := json.Get(data, "departments{teams}{members}{role}")
	fmt.Printf("   Member roles: %v\n", memberRoles)
}

func demonstrateMultiFieldExtraction(data string) {
	fmt.Println("\n3. Multi-field Extraction (Subset Objects)")
	fmt.Println("------------------------------------------")

	// Extract a subset of fields from a single object.
	// Only the listed fields are kept; everything else is dropped.
	member := json.GetObject(data, "departments[0].teams[0].members[0]{name,role}")
	fmt.Printf("   Single member {name,role}: %v\n", member)

	// Apply the same subset to every object in an array.
	backendMembers, _ := json.Get(data, "departments[0].teams[0].members{name,role}")
	fmt.Printf("   Backend team {name,role}: %v\n", backendMembers)

	// Whitespace inside {} is tolerated: {name, role} normalizes to {name,role}.
	withSpaces, _ := json.Get(data, "departments[0].teams[0].members{name, role}")
	fmt.Printf("   With spaces {name, role}: %v\n", withSpaces)

	// Mix with indexing: subset fields from a specific element.
	second := json.GetObject(data, "departments[0].teams[0].members[1]{name,role}")
	fmt.Printf("   Second member {name,role}: %v\n", second)

	// Note: multi-field extraction returns an object (map[string]any), so prefer
	// Get/GetObject. GetString cannot convert containers — it returns the default
	// value (or "") instead, never a rendering of the map. A single field like
	// {name} is different — it returns the raw value, not a wrapped object.
}

func demonstrateFlatExtraction(data string) {
	fmt.Println("\n4. Flat Extraction")
	fmt.Println("------------------")

	// Flat extraction - flattens all nested arrays into single array
	// (Get errors are elided below; demo input is valid)

	// Extract all teams (flat) from all departments
	allTeams, _ := json.Get(data, "departments{flat:teams}")
	fmt.Printf("   All teams (flat): %v\n", allTeams)

	// Extract all team names from flattened teams
	teamNames, _ := json.Get(data, "departments{flat:teams}{name}")
	fmt.Printf("   All team names (flat): %v\n", teamNames)

	// Extract all skills from all members (using chained flat extractions)
	allSkills, _ := json.Get(data, "departments{flat:teams}{flat:members}{flat:skills}")
	fmt.Printf("   All skills (flat): %v\n", allSkills)

	// Extract member names with flat extraction
	allMemberNames, _ := json.Get(data, "departments{flat:teams}{flat:members}{name}")
	fmt.Printf("   All member names (flat): %v\n", allMemberNames)
}

func demonstrateDeepModifications(data string) {
	fmt.Println("\n5. Deep Modifications")
	fmt.Println("---------------------")

	// Set/Get errors are elided below (demo input is valid); see example 4.
	// Modify deep nested value
	updated, _ := json.Set(data, "departments[0].teams[0].members[0].role", "Senior Lead")
	newRole := json.GetString(updated, "departments[0].teams[0].members[0].role", "")
	fmt.Printf("   Updated role: %s\n", newRole)

	// Add new member to team
	newMember := map[string]any{
		"name":   "Frank",
		"role":   "Engineer",
		"skills": []string{"Rust", "WebAssembly"},
	}

	updated2, _ := json.Set(data, "departments[0].teams[0].members[+]", newMember)

	// Verify addition
	allMembers, _ := json.Get(updated2, "departments[0].teams[0].members{name}")
	fmt.Printf("   Backend members after addition: %v\n", allMembers)

	// SetCreate adds a nested path that doesn't exist yet, auto-creating
	// intermediate objects even when a custom Config turns CreatePaths off
	// (DefaultConfig enables CreatePaths, so plain Set auto-creates too).
	updated3, _ := json.SetCreate(data, "departments[0].budget.allocated", 1000000)
	budget, _ := json.Get(updated3, "departments[0].budget")
	fmt.Printf("   New budget path: %v\n", budget)
}

func demonstrateBatchOperations(data string) {
	fmt.Println("\n6. Batch Operations")
	fmt.Println("-------------------")

	// Batch update multiple deep paths (Set errors elided; demo input is valid)
	updates := map[string]any{
		"departments[0].name":                     "Engineering & Innovation",
		"departments[0].teams[0].members[0].name": "Alice Smith",
		"metadata.tags[0]":                        "technology",
	}
	updated, _ := json.SetMultiple(data, updates)

	newDeptName := json.GetString(updated, "departments[0].name", "")
	newMemberName := json.GetString(updated, "departments[0].teams[0].members[0].name", "")
	newTag := json.GetString(updated, "metadata.tags[0]", "")

	fmt.Printf("   After batch update:\n")
	fmt.Printf("   - Department: %s\n", newDeptName)
	fmt.Printf("   - Member: %s\n", newMemberName)
	fmt.Printf("   - Tag: %s\n", newTag)

	// Batch get multiple paths
	paths := []string{
		"organization",
		"departments[0].name",
		"departments[0].teams[0].name",
		"metadata.created",
	}

	results, err := json.GetMultiple(data, paths)
	if err != nil {
		log.Printf("Error: %v", err)
		return
	}

	fmt.Println("\n   Batch get results:")
	for path, value := range results {
		fmt.Printf("   - %s: %v\n", path, value)
	}

	// SetMultipleCreate auto-creates the "statistics" subtree for every update.
	newUpdates := map[string]any{
		"statistics.total_departments": 2,
		"statistics.total_teams":       3,
		"statistics.last_updated":      "2024-06-15",
	}
	updated2, _ := json.SetMultipleCreate(data, newUpdates)

	stats, _ := json.Get(updated2, "statistics")
	fmt.Printf("\n   New statistics section: %v\n", stats)
}
