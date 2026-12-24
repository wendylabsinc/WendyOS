package imagebuild

type CloseFunc func()

func (f CloseFunc) Close() error {
	f()
	return nil
}
