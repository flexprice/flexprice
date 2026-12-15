package service

import "context"

type Worker struct {
	ctx  context.Context // want `CL010: a struct never carries a ctx; take it as the first parameter of the method that needs it`
	name string
}

type Pair struct {
	first, // want `CL010: a struct never carries a ctx; take it as the first parameter of the method that needs it \(lines \d+-\d+\)`
	second context.Context
}

func (s *Service) withCtx(ctx context.Context) {
	run(context.Background()) // want `CL010: context.Background\(\) inside a function that has .ctx.; pass ctx on, or context.WithoutCancel\(ctx\) for work that must outlive the request`
	run(context.TODO())       // want `CL010: context.TODO\(\) inside a function that has .ctx.`
	go func() {
		run(context.Background()) // want `CL010: context.Background\(\) inside a function that has .ctx.`
	}()
	run(context.WithoutCancel(ctx))
}

func (s *Service) renamed(requestCtx context.Context) {
	run(context.Background()) // want `CL010: context.Background\(\) inside a function that has .requestCtx.`
}

func (s *Service) nilGuard(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	run(ctx)
}

func (s *Service) overwrite(ctx context.Context) {
	ctx = context.Background() // want `CL010: context.Background\(\) inside a function that has .ctx.`
	run(ctx)
}

func (s *Service) guardedButMore(ctx context.Context) {
	if ctx == nil {
		run(nil)
		ctx = context.Background() // want `CL010: context.Background\(\) inside a function that has .ctx.`
	}
	run(ctx)
}

func (s *Service) todoGuard(ctx context.Context) {
	if ctx == nil {
		ctx = context.TODO() // want `CL010: context.TODO\(\) inside a function that has .ctx.`
	}
	run(ctx)
}

func (s *Service) shadowGuard(ctx context.Context) {
	{
		var ctx context.Context
		if ctx == nil {
			ctx = context.Background() // want `CL010: context.Background\(\) inside a function that has .ctx.`
		}
		run(ctx)
	}
	run(ctx)
}

func (s *Service) shadowedNil(ctx context.Context) {
	nil := context.WithoutCancel(ctx)
	if ctx == nil {
		ctx = context.Background() // want `CL010: context.Background\(\) inside a function that has .ctx.`
	}
	run(ctx)
}

func (s *Service) blankCtx(_ context.Context) {
	run(context.Background())
}

func (s *Service) noCtx() {
	run(context.Background())
}

func newWorker() *Worker {
	return &Worker{name: "fine without ctx"}
}

func run(context.Context) {}
