package main

import (
	"fmt"
	"math"
	"runtime"
	"sort"
)

func main() {
	values := []float64{42.0, 7.5, 19.25, 3.14159, 100.0}
	sort.Float64s(values)

	var sum float64
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))

	fmt.Printf("Go toolchain: %s (%s/%s)\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
	fmt.Printf("Sorted values: %v\n", values)
	fmt.Printf("Count: %d, Sum: %.2f, Mean: %.2f, Sqrt(Sum): %.4f\n", len(values), sum, mean, math.Sqrt(sum))
}
