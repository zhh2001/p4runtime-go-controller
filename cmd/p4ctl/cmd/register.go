package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	p4configv1 "github.com/p4lang/p4runtime/go/p4/config/v1"
	p4v1 "github.com/p4lang/p4runtime/go/p4/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zhh2001/p4runtime-go-controller/v2/internal/resourceindex"
	"github.com/zhh2001/p4runtime-go-controller/v2/pipeline"
	"github.com/zhh2001/p4runtime-go-controller/v2/register"
)

func newRegisterCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "register", Short: "Read and write P4 register arrays"}
	var read, write registerFlags
	readCmd := &cobra.Command{
		Use:   "read",
		Short: "Read one register cell or the entire array",
		Example: "  p4ctl register read --name state --index 0\n" +
			"  p4ctl register read --name state",
		Args: cobra.NoArgs,
		RunE: read.run,
	}
	writeCmd := &cobra.Command{
		Use:     "write",
		Short:   "Write one register cell",
		Example: "  p4ctl register write --name state --index 0 --value 42",
		Args:    cobra.NoArgs,
		RunE:    write.run,
	}
	read.bind(readCmd)
	readCmd.Flags().Int64Var(&read.index, "index", -1, "register index (-1 for all cells)")
	write.bind(writeCmd)
	writeCmd.Flags().Int64Var(&write.index, "index", 0, "non-negative register index (required)")
	write.value = writeCmd.Flags().String("value", "", "decimal or 0x integer, or P4Data JSON for other types (required)")
	cmd.AddCommand(readCmd, writeCmd)
	return cmd
}

type registerFlags struct {
	name, path string
	index      int64
	value      *string // Only the write command has a value flag.
}

func (f *registerFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.name, "name", "", "register name or alias (required)")
	cmd.Flags().StringVar(&f.path, "p4info", "", "path to P4Info text proto (default: fetch from target)")
}

func (f *registerFlags) run(cmd *cobra.Command, _ []string) error {
	if f.name == "" {
		return fmt.Errorf("--name is required")
	}
	if cmd.Flags().Changed("p4info") && f.path == "" {
		return fmt.Errorf("--p4info path must not be empty")
	}
	if f.value != nil {
		if !cmd.Flags().Changed("index") || f.index < 0 {
			return fmt.Errorf("--index is required for writes and must be non-negative")
		}
		if *f.value == "" {
			return fmt.Errorf("--value is required")
		}
	} else if f.index < -1 {
		return fmt.Errorf("--index must be -1 or non-negative, got %d", f.index)
	}

	var p *pipeline.Pipeline
	var def *pipeline.RegisterDef
	var data *p4v1.P4Data
	var err error
	if f.path != "" {
		p, err = readPipeline(f.path)
		if err != nil {
			return err
		}
		def, data, err = f.prepare(p)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
	defer cancel()
	c, err := dialClient(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if p == nil {
		p, err = c.GetPipeline(ctx)
		if err != nil {
			return fmt.Errorf("get P4Info from target: %w", err)
		}
		def, data, err = f.prepare(p)
		if err != nil {
			return err
		}
	}
	reader, err := register.NewReader(c, p)
	if err != nil {
		return err
	}
	if f.value != nil {
		return reader.WriteData(ctx, f.name, f.index, data)
	}
	entries, err := reader.Read(ctx, f.name, f.index)
	if err != nil {
		return err
	}
	return printRegister(cmd, p, def, f.index, entries)
}

func (f *registerFlags) prepare(p *pipeline.Pipeline) (*pipeline.RegisterDef, *p4v1.P4Data, error) {
	def, ok := p.Register(f.name)
	if !ok {
		return nil, nil, fmt.Errorf("register %q not in pipeline", f.name)
	}
	raw := def.Raw()
	if err := resourceindex.Validate(f.index, int64(def.Size), raw.GetIndexTypeName().GetName(), f.value == nil); err != nil {
		return nil, nil, fmt.Errorf("register %q: %w", f.name, err)
	}
	if f.value == nil {
		return def, nil, nil
	}
	integer, err := registerIntegerType(p, raw.GetTypeSpec())
	if err != nil {
		return nil, nil, err
	}
	data, err := parseRegisterValue(integer, *f.value)
	if err != nil {
		return nil, nil, fmt.Errorf("%s[%d] --value: %w", def.Name, f.index, err)
	}
	return def, data, nil
}

type registerOutput struct {
	Name  string `json:"name"`
	ID    uint32 `json:"id"`
	Index int64  `json:"index,string"`
	Value any    `json:"value"`
}

func printRegister(cmd *cobra.Command, p *pipeline.Pipeline, def *pipeline.RegisterDef, index int64, entries []*p4v1.RegisterEntry) error {
	raw := def.Raw()
	integer, err := registerIntegerType(p, raw.GetTypeSpec())
	if err != nil {
		return err
	}
	rows := make([]registerOutput, 0, len(entries))
	for _, e := range entries {
		if e.GetRegisterId() != def.ID || e.GetIndex() == nil {
			return fmt.Errorf("expected register %q (id %d) with an index, got id %d and index %v", def.Name, def.ID, e.GetRegisterId(), e.GetIndex())
		}
		i := e.Index.Index
		if err := resourceindex.Validate(i, int64(def.Size), raw.GetIndexTypeName().GetName(), false); err != nil {
			return fmt.Errorf("register %q response: %w", def.Name, err)
		}
		if index != -1 && i != index {
			return fmt.Errorf("expected %s[%d], got index %d", def.Name, index, i)
		}
		value, err := registerValue(integer, e.GetData())
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", def.Name, i, err)
		}
		rows = append(rows, registerOutput{def.Name, def.ID, i, value})
	}
	if structuredOutput() {
		return writeStructuredOutput(cmd, rows)
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s[%d]: %s\n", row.Name, row.Index, row.Value); err != nil {
			return err
		}
	}
	return nil
}

type registerInteger struct {
	width  int32
	signed bool
}

// Resolve named integer types once per array. Other values retain their P4Data representation.
func registerIntegerType(p *pipeline.Pipeline, spec *p4configv1.P4DataTypeSpec) (*registerInteger, error) {
	if spec.GetNewType() != nil {
		types := p.Info().GetTypeInfo().GetNewTypes()
		for depth := 0; spec.GetNewType() != nil; depth++ {
			name := spec.GetNewType().GetName()
			decl := types[name]
			if decl == nil || depth >= len(types) {
				return nil, fmt.Errorf("unknown or recursive register type %q", name)
			}
			if translated := decl.GetTranslatedType(); translated != nil {
				if translated.GetSdnBitwidth() > 0 {
					return &registerInteger{width: translated.GetSdnBitwidth()}, nil
				}
				return nil, nil
			}
			spec = decl.GetOriginalType()
		}
	}
	bits := spec.GetBitstring()
	if bits.GetBit() != nil {
		return &registerInteger{width: bits.GetBit().GetBitwidth()}, nil
	}
	if bits.GetInt() != nil {
		return &registerInteger{width: bits.GetInt().GetBitwidth(), signed: true}, nil
	}
	return nil, nil
}

func registerValue(integer *registerInteger, data *p4v1.P4Data) (any, error) {
	if data.GetData() == nil {
		return nil, fmt.Errorf("missing register value")
	}
	if integer == nil {
		raw, err := protojson.Marshal(data)
		return json.RawMessage(raw), err
	}
	b := data.GetBitstring()
	if len(b) == 0 {
		return nil, fmt.Errorf("expected a nonempty P4Data.bitstring")
	}
	n := new(big.Int).SetBytes(b)
	if integer.signed && b[0]&0x80 != 0 {
		// P4Runtime sign-extends to the encoded byte length, even for int<9>.
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(len(b))*8))
	}
	if _, err := integer.byteLen(n); err != nil {
		return nil, err
	}
	return n.String(), nil
}

// byteLen checks the declared width and returns the shortest P4Runtime encoding length.
func (integer registerInteger) byteLen(n *big.Int) (int, error) {
	required := n.BitLen()
	if integer.signed {
		if n.Sign() < 0 {
			required = new(big.Int).Not(n).BitLen()
		}
		required++
	}
	if required > int(integer.width) {
		return 0, fmt.Errorf("register value exceeds %d-bit width", integer.width)
	}
	return max(1, (required+7)/8), nil
}

func parseRegisterValue(integer *registerInteger, value string) (*p4v1.P4Data, error) {
	if integer == nil {
		data := &p4v1.P4Data{}
		if err := protojson.Unmarshal([]byte(value), data); err != nil {
			return nil, fmt.Errorf("expected P4Data JSON: %w", err)
		}
		if data.Data == nil {
			return nil, fmt.Errorf("missing P4Data value")
		}
		return data, nil
	}

	digits, negative := strings.CutPrefix(value, "-")
	if negative && !integer.signed {
		return nil, fmt.Errorf("unsigned register requires a non-negative value")
	}
	base := 10
	if strings.HasPrefix(digits, "0x") || strings.HasPrefix(digits, "0X") {
		base, digits = 16, digits[2:]
	}
	n, ok := new(big.Int).SetString(digits, base)
	if !ok || strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
		return nil, fmt.Errorf("expected a decimal or 0x hexadecimal integer")
	}
	if negative {
		n.Neg(n)
	}
	size, err := integer.byteLen(n)
	if err != nil {
		return nil, err
	}
	if n.Sign() < 0 {
		// Encode the negative value in two's complement at its shortest byte width.
		n.Add(n, new(big.Int).Lsh(big.NewInt(1), uint(size)*8))
	}
	b := n.FillBytes(make([]byte, size))
	return &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: b}}, nil
}
