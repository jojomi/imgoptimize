package main

import (
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jojomi/imgoptimize/optimizer"
	"github.com/spf13/cobra"
)

var (
	version = "0.2.0"
)

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

var (
	outputPath    string
	quality       int
	stripMetadata bool
	silent        bool
	verbose       bool
	inplace       bool
	skipPostOptim bool

	// width/height flags now accept pixels (e.g. "800") or percent (e.g. "25%")
	widthStr  string
	heightStr string
)

var rootCmd = &cobra.Command{
	Use:   "imgoptimize [input-file|dir]...",
	Short: "Optimize image files (no scaling)",
	Long: `imgoptimize optimizes image files using pngquant/oxipng/zopflipng/jpegoptim/gifsicle.
Metadata (EXIF, GPS, XMP, ICC) is always stripped; images with a color profile are converted to sRGB first.
Accepts multiple files (e.g. shell globs like *.png) and directories (non-recursive; *_optimized.* files are skipped).
Optionally resize with --width and/or --height (maintains aspect ratio if only one is set).
Use the scale-down-to-filesize subcommand if you want to resize to a target file size.`,
	Args:    cobra.MinimumNArgs(1),
	RunE:    runJustOptimize,
	Version: version,
}

var scaleDownToFilesizeCmd = &cobra.Command{
	Use:   "scale-down-to-filesize [target-size] [input-file|dir]...",
	Short: "Scale down image to target file size",
	Long:  `Scale down an image file to reach a target file size using binary search for optimal quality.`,
	Args:  cobra.MinimumNArgs(2),
	RunE:  runOptimizeWithTarget,
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&outputPath, "output", "o", "", "output file path, format (jpg/png/webp), or :filename for input-relative path")
	rootCmd.PersistentFlags().IntVarP(&quality, "quality", "q", 85, "image quality (0-100)")
	rootCmd.PersistentFlags().BoolVar(&stripMetadata, "strip-metadata", false, "")
	_ = rootCmd.PersistentFlags().MarkDeprecated("strip-metadata", "metadata is always stripped now")
	rootCmd.PersistentFlags().BoolVarP(&silent, "silent", "s", false, "no output")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "verbose output (show optimizer discovery and execution)")
	rootCmd.PersistentFlags().BoolVarP(&inplace, "inplace", "i", false, "optimize file in-place")
	rootCmd.PersistentFlags().BoolVar(&skipPostOptim, "skip-post-optim", false, "skip post-optimization with pngquant/oxipng/zopflipng/jpegoptim/gifsicle")

	// Root command specific flags for dimensions (accept pixels or percent)
	rootCmd.Flags().StringVar(&widthStr, "width", "", "target width (pixels e.g. 800 or percent e.g. 50%)")
	rootCmd.Flags().StringVar(&heightStr, "height", "", "target height (pixels e.g. 600 or percent e.g. 50%)")

	rootCmd.AddCommand(scaleDownToFilesizeCmd)
}

// Root command: optimize one or more files/directories with optional resizing
func runJustOptimize(cmd *cobra.Command, args []string) error {
	files, err := expandInputs(args)
	if err != nil {
		return err
	}
	if err := checkMultiOutput(len(files)); err != nil {
		return err
	}
	return forEachFile(files, optimizeOne)
}

// checkMultiOutput rejects --output values that would make several files collide.
func checkMultiOutput(n int) error {
	if n <= 1 || outputPath == "" || inplace || isFormatOnly(outputPath) {
		return nil
	}
	return fmt.Errorf("--output must be a format (e.g. png) when optimizing multiple files")
}

// forEachFile runs fn per file, reports failures and keeps going.
func forEachFile(files []string, fn func(string) error) error {
	failed := 0
	for _, f := range files {
		if err := fn(f); err != nil {
			failed++
			fmt.Fprintf(os.Stderr, "✗ %s: %v\n", f, err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files failed", failed, len(files))
	}
	return nil
}

var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true}

// expandInputs turns files and directories into a flat file list.
func expandInputs(args []string) ([]string, error) {
	var files []string
	for _, a := range args {
		abs, err := filepath.Abs(a)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve input path: %w", err)
		}
		st, err := os.Stat(abs)
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("input file does not exist: %s", abs)
		} else if err != nil {
			return nil, fmt.Errorf("error checking input file: %w", err)
		}
		if !st.IsDir() {
			files = append(files, abs)
			continue
		}
		entries, err := os.ReadDir(abs)
		if err != nil {
			return nil, fmt.Errorf("failed to read directory: %w", err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			ext := filepath.Ext(name)
			if !imageExts[strings.ToLower(ext)] || strings.HasSuffix(strings.TrimSuffix(name, ext), "_optimized") {
				continue
			}
			files = append(files, filepath.Join(abs, name))
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no image files found")
	}
	return files, nil
}

func optimizeOne(origInput string) error {
	absInput, err := filepath.Abs(origInput)
	if err != nil {
		return fmt.Errorf("failed to resolve input path: %w", err)
	}

	if _, err := os.Stat(absInput); os.IsNotExist(err) {
		return fmt.Errorf("input file does not exist: %s", absInput)
	} else if err != nil {
		return fmt.Errorf("error checking input file: %w", err)
	}

	// read original image dimensions to resolve percent values
	origW, origH, err := readImageDimensions(absInput)
	if err != nil {
		return fmt.Errorf("failed to read image dimensions: %w", err)
	}
	if origW <= 0 || origH <= 0 {
		return fmt.Errorf("invalid image dimensions")
	}

	// parse width/height flags (pixels or percent)
	parseDim := func(name, val string, orig int) (set bool, pixels int, isPercent bool, pctVal float64, perr error) {
		if strings.TrimSpace(val) == "" {
			return false, 0, false, 0, nil
		}
		if strings.HasSuffix(val, "%") {
			num := strings.TrimSuffix(val, "%")
			fv, e := strconv.ParseFloat(num, 64)
			if e != nil {
				return true, 0, true, 0, fmt.Errorf("invalid %s percentage: %s", name, val)
			}
			if fv <= 0 || fv > 100 {
				return true, 0, true, 0, fmt.Errorf("%s percentage must be >0 and <=100: %s", name, val)
			}
			px := int(math.Round(float64(orig) * fv / 100.0))
			if px < 1 {
				px = 1
			}
			return true, px, true, fv, nil
		}
		iv, e := strconv.Atoi(val)
		if e != nil || iv <= 0 {
			return true, 0, false, 0, fmt.Errorf("invalid %s pixel value: %s", name, val)
		}
		return true, iv, false, 0, nil
	}

	wSet, wPx, wIsPct, wPctVal, err := parseDim("width", widthStr, origW)
	if err != nil {
		return err
	}
	hSet, hPx, hIsPct, hPctVal, err := parseDim("height", heightStr, origH)
	if err != nil {
		return err
	}

	// If only one dimension is set and it is percent, mirror percent to the other so aspect ratio is preserved
	if wSet && !hSet && wIsPct {
		hSet = true
		hIsPct = true
		hPctVal = wPctVal
		hPx = int(math.Round(float64(origH) * hPctVal / 100.0))
		if hPx < 1 {
			hPx = 1
		}
	}
	if hSet && !wSet && hIsPct {
		wSet = true
		wIsPct = true
		wPctVal = hPctVal
		wPx = int(math.Round(float64(origW) * wPctVal / 100.0))
		if wPx < 1 {
			wPx = 1
		}
	}

	// If both dimensions are set, ensure the aspect ratio is kept (no distortion).
	// Pixel values may deviate by 1px because each side is rounded independently.
	if wSet && hSet {
		var keepsAspect bool
		if wIsPct && hIsPct {
			keepsAspect = math.Abs(wPctVal-hPctVal) <= 1e-9
		} else {
			expectedH := float64(origH) * float64(wPx) / float64(origW)
			keepsAspect = math.Abs(expectedH-float64(hPx)) <= 1
		}
		if !keepsAspect {
			return fmt.Errorf("--width and --height would change aspect ratio; set only one dimension or provide matching percent values")
		}
	}

	output, err := resolveOutputPath(absInput, outputPath, inplace)
	if err != nil {
		return err
	}

	origStat, _ := os.Stat(absInput)

	// Use shared optimization function
	result, err := optimizer.OptimizeWithoutResize(optimizer.Config{
		InputPath:     absInput,
		OutputPath:    output,
		Quality:       quality,
		Silent:        silent,
		Verbose:       verbose,
		SkipPostOptim: skipPostOptim,
		Width: func() int {
			if wSet {
				return wPx
			}
			return 0
		}(),
		Height: func() int {
			if hSet {
				return hPx
			}
			return 0
		}(),
	})
	if err != nil {
		return fmt.Errorf("optimization failed: %w", err)
	}

	if !silent {
		fmt.Printf("✓ Optimized: %s → %s\n", absInput, output)
		fmt.Printf("  Original size: %s\n", formatBytes(origStat.Size()))
		// show final size plus percent smaller/larger compared to original
		origSize := origStat.Size()
		finalSize := result.FinalSize
		if origSize > 0 {
			ratio := float64(finalSize) / float64(origSize)
			if finalSize < origSize {
				pct := int(math.Round((1.0 - ratio) * 100.0))
				fmt.Printf("  Final size: %s (%d%% smaller)\n", formatBytes(finalSize), pct)
			} else if finalSize > origSize {
				pct := int(math.Round((ratio - 1.0) * 100.0))
				fmt.Printf("  Final size: %s (%d%% larger)\n", formatBytes(finalSize), pct)
			} else {
				fmt.Printf("  Final size: %s (no change)\n", formatBytes(finalSize))
			}
		} else {
			fmt.Printf("  Final size: %s\n", formatBytes(result.FinalSize))
		}
		if result.Dimensions != "" {
			label := "Dimensions"
			if wSet || hSet {
				label = "New dimensions"
			}
			fmt.Printf("  %s: %s\n", label, result.Dimensions)
		}
		if len(result.OptimizersUsed) > 0 {
			fmt.Printf("  Optimizers: %s\n", strings.Join(result.OptimizersUsed, ", "))
		}
	}

	return nil
}

// Subcommand: optimize with resizing to target size
func runOptimizeWithTarget(cmd *cobra.Command, args []string) error {
	targetSizeStr := args[0]
	targetBytes, err := optimizer.ParseSize(targetSizeStr)
	if err != nil {
		return err
	}
	files, err := expandInputs(args[1:])
	if err != nil {
		return err
	}
	if err := checkMultiOutput(len(files)); err != nil {
		return err
	}
	return forEachFile(files, func(f string) error { return optimizeToTarget(f, targetBytes) })
}

func optimizeToTarget(absInput string, targetBytes int64) error {
	output, err := resolveOutputPath(absInput, outputPath, inplace)
	if err != nil {
		return err
	}

	config := optimizer.Config{
		InputPath:     absInput,
		OutputPath:    output,
		TargetBytes:   targetBytes,
		Quality:       quality,
		Silent:        silent,
		Verbose:       verbose,
		SkipPostOptim: skipPostOptim,
	}

	opt := optimizer.New(config)
	result, err := opt.Optimize()
	if err != nil {
		return fmt.Errorf("optimization failed: %w", err)
	}

	if !silent {
		fmt.Printf("✓ Optimized: %s → %s\n", absInput, output)
		// show final size plus percent change vs original
		origSize := result.OriginalSize
		finalSize := result.FinalSize
		fmt.Printf("  Original size: %s\n", formatBytes(origSize))
		if origSize > 0 {
			ratio := float64(finalSize) / float64(origSize)
			if finalSize < origSize {
				pct := int(math.Round((1.0 - ratio) * 100.0))
				fmt.Printf("  Final size: %s (%d%% smaller)\n", formatBytes(finalSize), pct)
			} else if finalSize > origSize {
				pct := int(math.Round((ratio - 1.0) * 100.0))
				fmt.Printf("  Final size: %s (%d%% larger)\n", formatBytes(finalSize), pct)
			} else {
				fmt.Printf("  Final size: %s (no change)\n", formatBytes(finalSize))
			}
		} else {
			fmt.Printf("  Final size: %s\n", formatBytes(result.FinalSize))
		}
		fmt.Printf("  Scale: %d%%\n", result.FinalScale)
		fmt.Printf("  Iterations: %d\n", result.Iterations)
		if len(result.OptimizersUsed) > 0 {
			fmt.Printf("  Optimizers: %s\n", strings.Join(result.OptimizersUsed, ", "))
		}
	}

	return nil
}

// Shared output path resolution logic
func resolveOutputPath(inputFile, outputPath string, inplace bool) (string, error) {
	// inputFile expected to be absolute (caller ensures this). Normalize input anyway.
	absInputFile, err := filepath.Abs(inputFile)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path: %w", err)
	}

	if inplace {
		return absInputFile, nil
	}

	var out string
	if outputPath == "" {
		ext := filepath.Ext(absInputFile)
		base := strings.TrimSuffix(absInputFile, ext)
		out = fmt.Sprintf("%s_optimized%s", base, ext)
	} else if strings.HasPrefix(outputPath, ":") {
		inputDir := filepath.Dir(absInputFile)
		relativeOutput := strings.TrimPrefix(outputPath, ":")
		out = filepath.Join(inputDir, relativeOutput)
	} else if isFormatOnly(outputPath) {
		ext := filepath.Ext(absInputFile)
		base := strings.TrimSuffix(absInputFile, ext)
		newExt := normalizeExtension(outputPath)
		out = fmt.Sprintf("%s_optimized.%s", base, newExt)
	} else {
		out = outputPath
	}

	absOut, err := filepath.Abs(out)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute output path: %w", err)
	}
	return absOut, nil
}

// readImageDimensions falls back to ImageMagick for formats Go cannot decode (e.g. WebP, AVIF).
func readImageDimensions(path string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to open input file: %w", err)
	}
	cfg, _, decodeErr := image.DecodeConfig(f)
	f.Close()
	if decodeErr == nil {
		return cfg.Width, cfg.Height, nil
	}

	identifyArgs := []string{"identify", "-format", "%w %h", path + "[0]"}
	out, err := exec.Command("magick", identifyArgs...).Output()
	if errors.Is(err, exec.ErrNotFound) {
		out, err = exec.Command(identifyArgs[0], identifyArgs[1:]...).Output()
	}
	if err != nil {
		return 0, 0, fmt.Errorf("%w (imagemagick fallback failed: %v)", decodeErr, err)
	}

	var w, h int
	if _, err := fmt.Sscanf(string(out), "%d %d", &w, &h); err != nil {
		return 0, 0, fmt.Errorf("unexpected identify output %q: %w", out, err)
	}
	return w, h, nil
}

func isFormatOnly(output string) bool {
	normalized := strings.ToLower(strings.TrimSpace(output))
	if strings.Contains(normalized, "/") || strings.Contains(normalized, "\\") {
		return false
	}
	switch normalized {
	case "jpg", "jpeg", "png", "webp", "gif", "bmp", "tiff", "tif":
		return true
	}
	return false
}

func normalizeExtension(format string) string {
	normalized := strings.ToLower(strings.TrimSpace(format))
	return strings.TrimPrefix(normalized, ".")
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
