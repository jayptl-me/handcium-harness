package main

import (
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
)

func bundleMatches(root, stage string) (bool, error) {
	current, err := os.OpenRoot(root)
	if err != nil {
		return false, err
	}
	defer current.Close()
	expected, err := os.OpenRoot(stage)
	if err != nil {
		return false, err
	}
	defer expected.Close()
	paths := []string{binary("", "handcium"), binary("", "handcium-harness"), binary("", "tunnel-client"), filepath.Join("extension", "manifest.json")}
	for _, name := range paths {
		left, err := current.Lstat(name)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		right, err := expected.Stat(name)
		if err != nil {
			return false, err
		}
		if !left.Mode().IsRegular() || left.Mode().Perm() != right.Mode().Perm() {
			return false, nil
		}
		leftSum, err := hashRootFile(current, name)
		if err != nil {
			return false, err
		}
		rightSum, err := hashRootFile(expected, name)
		if err != nil {
			return false, err
		}
		if leftSum != rightSum {
			return false, nil
		}
	}
	return true, nil
}

func hashRootFile(root *os.Root, name string) ([sha256.Size]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		return [sha256.Size]byte{}, errors.Join(copyErr, closeErr)
	}
	var sum [sha256.Size]byte
	copy(sum[:], hash.Sum(nil))
	return sum, nil
}
