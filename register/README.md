# Register arrays

Use `p4ctl` and the Go SDK to write individual register cells and read the whole array over P4Runtime (gRPC). Both accept the register's full P4Info name or alias and work without a Thrift connection.

## Start BMv2 and install the pipeline

The [example P4 program](../test/integration/testdata/resources.p4) declares `MyIngress.state` (alias `state`) with four `bit<9>` cells. Indexes run from 0 to 3 and values from 0 to 511. The quickstart's L2 program has no such register.

You need Go 1.26 or newer, `p4c-bm2-ss` and a `simple_switch_grpc` build that supports P4Runtime `RegisterEntry` reads and writes. This example was verified with BMv2 1.15.9 and PI v0.1.7.

Start a dedicated switch in one terminal. Leave it running for both examples. No data ports or packet traffic are needed.

```sh
simple_switch_grpc --no-p4 --device-id 1 -- --grpc-server-addr 127.0.0.1:9559
```

In a second terminal, work from the repository root. Use a checkout of [v2.1.0](../docs/release-notes/v2.1.0.md) or later so the local CLI includes `p4ctl register`. Build the CLI, compile the P4 program and install it on the new switch.

```sh
mkdir -p build/registers
go build -o build/registers/p4ctl ./cmd/p4ctl
p4c-bm2-ss --arch v1model \
  --p4runtime-files build/registers/resources.p4info.txtpb \
  -o build/registers/resources.json test/integration/testdata/resources.p4
export P4CTL_ADDR=127.0.0.1:9559 P4CTL_DEVICE_ID=1
./build/registers/p4ctl pipeline set \
  --p4info build/registers/resources.p4info.txtpb \
  --config build/registers/resources.json
```

## Write and read a cell with p4ctl

Write 42 to cell 0 using the alias, then read it by its full name. Both commands fetch P4Info from the switch.

```sh
./build/registers/p4ctl register write --name state --index 0 --value 42
./build/registers/p4ctl register read --name MyIngress.state --index 0
```

On success the write leaves stdout empty. The read prints `MyIngress.state[0]: 42`. Connection and arbitration logs go to stderr.

Omit `--index` to read all four cells. This command uses the local P4Info file and prints a JSON array. The object for cell 0 has `"index": "0"` and `"value": "42"`.

```sh
./build/registers/p4ctl register read --name state \
  --p4info build/registers/resources.p4info.txtpb --output=json
```

See the [CLI guide](../cmd/p4ctl/README.md#6-read-and-write-registers) for hexadecimal integers, signed values and structured input.

## Write a second cell and read the array in Go

Save the following program as `build/registers/main.go`. It uses the installed pipeline, writes 511 to cell 3 and reads all four cells. Each entry carries its own index, so the program works in any response order.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/zhh2001/p4runtime-go-controller/v2/client"
	"github.com/zhh2001/p4runtime-go-controller/v2/codec"
	"github.com/zhh2001/p4runtime-go-controller/v2/register"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := client.Dial(ctx, "127.0.0.1:9559",
		client.WithDeviceID(1),
		client.WithElectionID(client.ElectionID{Low: 1}),
		client.WithInsecure(),
	)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.BecomePrimary(ctx); err != nil {
		return err
	}

	p, err := c.GetPipeline(ctx)
	if err != nil {
		return err
	}
	r, err := register.NewReader(c, p)
	if err != nil {
		return err
	}
	if err := r.Write(ctx, "state", 3, codec.MustEncodeUint(511, 9)); err != nil {
		return err
	}
	entries, err := r.Read(ctx, "state", -1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		value, err := codec.DecodeUint(entry.GetData().GetBitstring())
		if err != nil {
			return err
		}
		fmt.Printf("state[%d] = %d\n", entry.GetIndex().GetIndex(), value)
	}
	return nil
}
```

Run the program and use the CLI to check the cell it wrote.

```sh
go run ./build/registers/main.go
./build/registers/p4ctl register read --name state --index 3
```

The Go output includes `state[0] = 42` and `state[3] = 511`. The CLI prints `MyIngress.state[3]: 511`. Stop the switch with Ctrl+C when finished.

## Register values in Go

`register.Reader.Read` returns entries with raw `P4Data` values. Use `r.Read(ctx, "state", 0)` to select cell 0 or pass `-1` for the whole array. Writes use `MODIFY` and require a single non-negative index. Ordinary indexes must be below the P4Info array size. For named index types, the SDK passes the numeric index to the target for translation and validation.

### Integers

Use `Write` for `bit<W>` and `int<W>`. For unsigned values up to 64 bits, `codec.EncodeUint` and `codec.DecodeUint` convert between Go integers and register bytes. The example uses `codec.MustEncodeUint` for the constant 511, which fits in 9 bits and encodes as `01 ff`.

Integer bytes use big-endian order. Signed integers use two's complement, with the first byte's high bit indicating the sign. For example, `00 80` is positive 128, `80` is negative 128, and `ff 7f` is negative 129. The SDK checks the declared width and removes redundant zero or sign extension bytes. Empty integer input becomes `00`.

### Other P4 types

Use `WriteData` with the `P4Data` field that matches the P4Info declaration. For example, if your program declares a boolean register named `enabled`, set the bool field explicitly even for `false`. Here `p4v1` refers to `github.com/p4lang/p4runtime/go/p4/v1`.

```go
err = r.WriteData(ctx, "enabled", 0, &p4v1.P4Data{
	Data: &p4v1.P4Data_Bool{Bool: false},
})
```

Tuples and structs require every member in declaration order. Headers require the declared fields in order when valid, and no fields when invalid. A header union specifies its valid member by name, or leaves both the name and header unset when invalid. Header and header union stacks require exactly the declared number of entries.

Safe enums and errors use declared member names. Serializable enums use `P4Data.enum_value` and may contain any value that fits the underlying width. Named types follow their original type or their translated SDN representation. Numeric translations use the SDN width. String translations use `P4Data.bitstring` and retain all bytes, including an empty value and leading zeros.

Varbits use `P4Data.varbit` with an explicit `bitwidth` between zero and the declared maximum. The byte length must be `ceil(bitwidth / 8)`, and unused high bits must be zero. Leading zero bytes are retained because they contribute to the length. Zero bits require an empty byte string. Varbit fields in valid headers are unsupported because `P4Header` has no field for their dynamic bitwidth.

### Write errors

Both write methods copy the accepted value before making an RPC. Invalid types, shapes, widths and missing declarations return locally without a write request. A nil `P4Data` is an error. Numeric overflow wraps `errors.ErrInvalidBitWidth`.

If a write returns `errors.ErrTargetUnsupported`, the target reported `UNIMPLEMENTED`. Check [target support](../docs/target-support.md) for the BMv2 and PI versions tested with register operations.
