package json

import "fmt"

// exampleUser is the decode target for ExampleUnmarshal.
type exampleUser struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

func ExampleGet() {
	value, err := Get(`{"user":{"name":"John"}}`, "user.name")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(value)
	// Output: John
}

func ExampleSet() {
	result, err := Set(`{"user":{}}`, "user.age", 30)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(result)
	// Output: {"user":{"age":30}}
}

func ExampleGetString() {
	jsonStr := `{"user":{"name":"John"}}`
	fmt.Println(GetString(jsonStr, "user.name"), GetString(jsonStr, "user.missing", "anonymous"))
	// Output: John anonymous
}

func ExampleValid() {
	fmt.Println(Valid([]byte(`{"a":1}`)), Valid([]byte(`{`)))
	// Output: true false
}

func ExampleMarshal() {
	data, err := Marshal(map[string]string{"name": "John"})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(string(data))
	// Output: {"name":"John"}
}

func ExampleUnmarshal() {
	var user exampleUser
	err := Unmarshal([]byte(`{"name":"John","age":30}`), &user)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Printf("%s is %d\n", user.Name, user.Age)
	// Output: John is 30
}

func ExampleNew() {
	processor, err := New()
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() { _ = processor.Close() }() // best-effort cleanup

	out, err := processor.Get(`{"items":[{"id":7}]}`, "items[0].id")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(out)
	// Output: 7
}
